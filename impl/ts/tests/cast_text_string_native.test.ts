// Runtime text → timestamp / timestamptz / interval / bytea casts — the parts the PG-clean oracle
// corpus cannot express (spec/types/casts.toml, spec/design/types.md §5). The accepted grammars
// AGREE with PostgreSQL and are oracle-checked in suites/cast/text_to_string_native.test (run on
// every core); this file covers only the DIVERGENCES: the jed-stricter input grammars (identical to
// the literal path), the SQLSTATE subcodes that differ from PG, the casts PostgreSQL has that jed
// has not built (0A000), the i64 guard on the session-zone shift, and $1::interval. Every
// cast is on a NON-LITERAL text column, so it exercises the per-row eval path, not the resolve-time
// literal fold. Mirrors impl/go/cast_text_string_native_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import { EngineError } from "../src/tooling.ts";
import { intervalValue, render } from "../src/value.ts";
import { dbWith, errCode, query, queryOutcome } from "./util.ts";

// Build t(id i32 pk, s text) with one row per string (id = 1..).
function seeded(rows: string[]): ReturnType<typeof dbWith> {
  const stmts = ["CREATE TABLE t (id i32 PRIMARY KEY, s text)"];
  for (const [i, s] of rows.entries()) {
    stmts.push(`INSERT INTO t VALUES (${i + 1}, '${s}')`);
  }
  return dbWith(stmts);
}

test("runtime text → string-native casts: jed-stricter grammars and differing SQLSTATEs", () => {
  const cases: [string, string, string][] = [
    ["now", "s :: timestamp", "22007"], // PG: the statement time; jed: no clock specials
    ["today", "s :: timestamptz", "22007"], // PG: midnight today; jed: no clock specials
    ["epoch", "s :: timestamp", "22007"], // PG: 1970-01-01 00:00:00; jed: not accepted
    ["01/15/2024 12:00", "s :: timestamp", "22007"], // PG (DateStyle MDY) accepts; jed: ISO only
    ["2024-01-01 12:00:00+16", "s :: timestamptz", "22008"], // PG: 22009 displacement
    ["2147483648 days", "s :: interval", "22008"], // PG: 22015 interval field overflow
    ["\\x0", "s :: bytea", "22P02"], // PG: 22023 odd number of hex digits
    ["\\xzz", "s :: bytea", "22P02"], // PG: 22023 invalid hexadecimal digit
  ];
  for (const [s, expr, want] of cases) {
    const db = seeded([s]);
    assert.equal(
      errCode(() => db.execute(`SELECT ${expr} FROM t WHERE id = 1`)),
      want,
      `${s} ${expr}`,
    );
  }
});

test("a cast PostgreSQL has and jed has not built is 0A000", () => {
  // A cast PostgreSQL has and jed has not built is a deferral (0A000), not a missing cast (42846,
  // suites/cast/missing_cast.test): PostgreSQL 18's integer ⇄ bytea, jsonb → boolean / a number,
  // runtime text → a range, and an element pair with a cast the element-wise cast does not run.
  const db = dbWith([
    "CREATE TABLE t (id i32 PRIMARY KEY, s text, jb jsonb, by bytea)",
    "INSERT INTO t VALUES (1, '[1,2)', '1', '\\x01')",
  ]);
  for (const sql of [
    "SELECT 1::bytea",
    "SELECT id::i64::bytea FROM t",
    "SELECT by::i32 FROM t",
    "SELECT jb::boolean FROM t",
    "SELECT jb::i32 FROM t",
    "SELECT jb::decimal FROM t",
    "SELECT s::int4range FROM t",
    "SELECT ARRAY[by]::i64[] FROM t",
    "SELECT ARRAY[DATE '2024-01-01']::timestamp[]",
  ]) {
    assert.equal(
      errCode(() => db.execute(sql)),
      "0A000",
      sql,
    );
  }
});

test("runtime text → timestamptz: a session-zone shift past i64 traps 22008", () => {
  // A wall clock just below jed's i64 ceiling, read in a UTC-5 session (the POSIX fixed-offset
  // spelling '+05:00' — positive is WEST), shifts past i64: 22008, never an out-of-range instant.
  const db = seeded(["294247-01-10 04:00:00"]);
  db.setTimeZone("+05:00");
  assert.equal(
    errCode(() => db.execute("SELECT s :: timestamptz FROM t WHERE id = 1")),
    "22008",
  );
  // The same wall clock in UTC is representable.
  db.setTimeZone("UTC");
  assert.equal(query(db, "SELECT s :: timestamptz FROM t WHERE id = 1").length, 1);
});

test("runtime text → timestamptz reads an offset-less string in a fixed-offset session zone", () => {
  // A fixed-offset session zone needs no tz data: '-02:00' is UTC+2, so 12:00 local is 10:00 UTC.
  const db = seeded(["2024-07-15 12:00:00", "2024-07-15 12:00:00+00"]);
  db.setTimeZone("-02:00");
  const utc = "(s :: timestamptz) AT TIME ZONE 'UTC'";
  assert.deepEqual(query(db, `SELECT ${utc} FROM t WHERE id = 1`), [["2024-07-15 10:00:00"]]);
  assert.deepEqual(query(db, `SELECT ${utc} FROM t WHERE id = 2`), [["2024-07-15 12:00:00"]]);
});

test("$1::interval types the parameter as interval", () => {
  const db = seeded([]);
  const o = queryOutcome(db, "SELECT $1::interval", [
    intervalValue({ months: 0, days: 3, micros: 0n }),
  ]);
  if (o.kind !== "query") throw new Error("expected a query result");
  assert.equal(render(o.rows[0][0]), "3 days");
});

test("bytea hex error messages are PostgreSQL's", () => {
  // PostgreSQL's hex_decode_safe messages, shared by bytea hex input on the literal and per-row
  // paths (jed's code 22P02, PG's 22023) and decode(s, 'hex') (22023, as PG). The corpus checks
  // only the SQLSTATE, so the message — part of the cross-core contract — is pinned here.
  const cases: [string, string][] = [
    ["\\x0 1", 'invalid hexadecimal digit: " "'],
    ["\\x 0", "invalid hexadecimal data: odd number of digits"],
    ["\\xzz1", 'invalid hexadecimal digit: "z"'],
    ["\\x0é", 'invalid hexadecimal digit: "é"'],
  ];
  for (const [s, want] of cases) {
    const db = seeded([s]);
    for (const [sql, code] of [
      [`SELECT '${s}' :: bytea`, "22P02"],
      ["SELECT s :: bytea FROM t", "22P02"],
      [`SELECT decode('${s.slice(2)}', 'hex')`, "22023"],
    ]) {
      assert.throws(
        () => db.execute(sql!),
        (e: unknown) =>
          e instanceof EngineError && e.code() === code && e.message === `${code}: ${want}`,
        sql,
      );
    }
  }
});
