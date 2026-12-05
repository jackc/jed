// Enum types (spec/design/enum.md): what the corpus cannot express — `ALTER TYPE … ADD VALUE` over a
// demand-paged file whose leaves were faulted under the old label table, across a reopen, inside a
// rolled-back transaction, against a prepared plan cached before the label existed, and the
// sort-key exhaustion bound (54000) after well over a thousand insertions at one position. Mirrors
// impl/rust/tests/enum_type.rs.

import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { EnumType, validSortKey } from "../src/enum_type.ts";
import { createDatabase, EngineError, openDatabase, type Session } from "../src/tooling.ts";
import { intValue, textValue, type Value } from "../src/value.ts";
import { errCode, query } from "./util.ts";
import { memDb } from "./mem_db.ts";

function run(db: Session, sql: string): void {
  db.execute(sql);
}

function err(db: Session, sql: string): string {
  return errCode(() => db.execute(sql));
}

// A multi-leaf table of enum keys and values, faulted from disk under the original label table, takes
// a label added between two existing ones — in a key, a value, an array element, and a composite
// field — and reads back in declaration order, before and after a reopen.
test("ADD VALUE over a demand-paged file", () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-enum-"));
  const path = join(dir, "paged.jed");
  try {
    {
      const database = createDatabase(path, { pageSize: 256, skipFsync: true });
      const db = database.session();
      run(db, "CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')");
      run(db, "CREATE TYPE note AS (m mood, n i32)");
      run(db, "CREATE TABLE t (id i32 PRIMARY KEY, m mood, ms mood[], nt note)");
      run(db, "CREATE TABLE k (m mood PRIMARY KEY, id i32)");
      for (let i = 0; i < 60; i++) {
        const m = ["sad", "ok", "happy"][i % 3]!;
        run(db, `INSERT INTO t VALUES (${i}, '${m}', '{${m},sad}', ROW('${m}', ${i}))`);
      }
      run(db, "INSERT INTO k VALUES ('sad', 1), ('ok', 2), ('happy', 3)");
      db.close();
      database.close();
    }
    {
      const database = openDatabase(path, { skipFsync: true });
      const db = database.session();
      // Fault every leaf under the original label table.
      assert.deepStrictEqual(query(db, "SELECT count(*) FROM t WHERE m = 'ok'"), [["20"]]);
      run(db, "ALTER TYPE mood ADD VALUE 'meh' BEFORE 'ok'");
      run(db, "INSERT INTO t VALUES (100, 'meh', '{meh,ok}', ROW('meh', 100))");
      run(db, "INSERT INTO k VALUES ('meh', 4)");
      run(db, "UPDATE t SET m = 'meh' WHERE id = 1");
      assert.deepStrictEqual(query(db, "SELECT m, id FROM k ORDER BY m"), [
        ["sad", "1"],
        ["meh", "4"],
        ["ok", "2"],
        ["happy", "3"],
      ]);
      assert.deepStrictEqual(
        query(
          db,
          "SELECT id, m, ms, nt FROM t WHERE m BETWEEN 'sad' AND 'meh' AND id IN (0, 1, 100) ORDER BY m, id",
        ),
        [
          ["0", "sad", "{sad,sad}", "(sad,0)"],
          ["1", "meh", "{ok,sad}", "(ok,1)"],
          ["100", "meh", "{meh,ok}", "(meh,100)"],
        ],
      );
      db.close();
      database.close();
    }
    {
      const database = openDatabase(path, { skipFsync: true });
      const db = database.session();
      assert.deepStrictEqual(query(db, "SELECT enum_range(NULL::mood)"), [["{sad,meh,ok,happy}"]]);
      assert.deepStrictEqual(query(db, "SELECT count(*) FROM t WHERE m < 'ok'"), [["22"]]);
      assert.deepStrictEqual(query(db, "SELECT ms FROM t WHERE id = 100"), [["{meh,ok}"]]);
      db.close();
      database.close();
    }
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// ADD VALUE is transactional DDL: rolled back, the label is gone again; inside the transaction it is
// usable at once (enum.md §1.1, the ledgered divergence from PostgreSQL's 55P04).
test("ADD VALUE rolls back", () => {
  const db = memDb().session();
  run(db, "CREATE TYPE mood AS ENUM ('sad', 'happy')");
  run(db, "CREATE TABLE t (m mood PRIMARY KEY)");
  run(db, "BEGIN");
  run(db, "ALTER TYPE mood ADD VALUE 'ok' AFTER 'sad'");
  run(db, "INSERT INTO t VALUES ('ok'), ('happy')");
  assert.deepStrictEqual(query(db, "SELECT m FROM t ORDER BY m"), [["ok"], ["happy"]]);
  run(db, "ROLLBACK");
  assert.equal(err(db, "SELECT 'ok'::mood"), "22P02");
  assert.deepStrictEqual(query(db, "SELECT m FROM t"), []);
  assert.deepStrictEqual(query(db, "SELECT enum_range(NULL::mood)"), [["{sad,happy}"]]);
});

function rowsOf(db: Session, stmt: ReturnType<Session["prepareStatement"]>, params: Value[]) {
  const rows = db.queryPrepared(stmt, params);
  try {
    return [...rows];
  } finally {
    rows.close();
  }
}

// A prepared statement planned before ADD VALUE re-plans against the new label table: the catalog
// generation moved, and a bound text parameter reads by enum_in.
test("a prepared plan sees an added label", () => {
  const database = memDb();
  const db = database.session();
  run(db, "CREATE TYPE mood AS ENUM ('sad', 'happy')");
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, m mood)");
  const ins = db.prepareStatement("INSERT INTO t VALUES ($1, $2)");
  const sel = db.prepareStatement("SELECT id FROM t WHERE m = $1 ORDER BY id");
  db.executePrepared(ins, [intValue(1n), textValue("sad")]);
  assert.equal(
    errCode(() => db.executePrepared(ins, [intValue(2n), textValue("ok")])),
    "22P02",
  );
  run(db, "ALTER TYPE mood ADD VALUE 'ok' BEFORE 'happy'");
  db.executePrepared(ins, [intValue(2n), textValue("ok")]);
  assert.deepStrictEqual(rowsOf(db, sel, [textValue("ok")]), [[intValue(2n)]]);
  // An enum result reads as its label through the ergonomic host surface.
  assert.deepStrictEqual(database.get("SELECT m FROM t WHERE id = 2"), { m: "ok" });
});

// Repeated insertion at one position lengthens the new keys by about one byte per seven labels; past
// 255 bytes ADD VALUE is 54000 and changes nothing (enum.md §3).
test("sort-key exhaustion is 54000", () => {
  const db = memDb().session();
  run(db, "CREATE TYPE e AS ENUM ('a', 'b')");
  let added = 0;
  for (;;) {
    try {
      db.execute(`ALTER TYPE e ADD VALUE 'x${added}' AFTER 'a'`);
      added++;
    } catch (e) {
      assert.ok(e instanceof EngineError);
      assert.equal(e.code(), "54000");
      break;
    }
    assert.ok(added < 5000, "the sort key never ran out");
  }
  assert.ok(added > 1000, `only ${added} insertions fit`);
  // The rejected label was not added; the type still orders correctly.
  assert.equal(err(db, `SELECT 'x${added}'::e`), "22P02");
  assert.deepStrictEqual(query(db, "SELECT enum_first(NULL::e), enum_last(NULL::e)"), [["a", "b"]]);
  assert.deepStrictEqual(query(db, "SELECT 'x0'::e > 'x1'::e AND 'x1'::e > 'a'::e"), [["true"]]);
});

// The label table itself: repeated insertion at one position keeps every key well-formed and
// strictly ascending until the 255-byte bound (the Rust enum_type unit test).
test("repeated insertion keeps keys ordered until the bound", () => {
  let t = EnumType.create("e", ["a", "b"]);
  let n = 0;
  for (;;) {
    try {
      t = t.withLabel(`x${n}`, 1);
      n++;
    } catch (e) {
      assert.ok(e instanceof EngineError);
      assert.equal(e.code(), "54000");
      break;
    }
  }
  assert.ok(n > 1000, `${n} insertions`);
  for (let i = 1; i < t.labels.length; i++) {
    assert.ok(Buffer.compare(t.labels[i - 1]!.sortKey, t.labels[i]!.sortKey) < 0);
    assert.ok(validSortKey(t.labels[i]!.sortKey));
  }
});

// A view that outputs an enum depends on the type (enum.md §4, views.md §6): DROP TYPE is 2BP01, and
// CASCADE drops the view. A column retyped from text to an enum reads every value by enum_in and keeps
// its default as the label's expression default; retyped back, the labels render.
test("view dependency and retype", () => {
  const db = memDb().session();
  run(db, "CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')");
  run(db, "CREATE VIEW v AS SELECT 'ok'::mood AS m");
  assert.equal(err(db, "DROP TYPE mood"), "2BP01");
  run(db, "DROP TYPE mood CASCADE");
  assert.equal(err(db, "SELECT * FROM v"), "42P01");

  run(db, "CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')");
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, m text DEFAULT 'ok')");
  run(db, "INSERT INTO t VALUES (1, 'happy'), (2, 'sad')");
  run(db, "ALTER TABLE t ALTER COLUMN m TYPE mood");
  run(db, "INSERT INTO t (id) VALUES (3)");
  assert.deepStrictEqual(query(db, "SELECT id, m FROM t ORDER BY m"), [
    ["2", "sad"],
    ["3", "ok"],
    ["1", "happy"],
  ]);
  assert.deepStrictEqual(
    query(db, "SELECT type, column_default FROM jed_columns WHERE table_name = 't' AND name = 'm'"),
    [["mood", "'ok'"]],
  );
  assert.equal(err(db, "INSERT INTO t VALUES (4, 'meh')"), "22P02");
  assert.equal(err(db, "ALTER TABLE t ALTER COLUMN id TYPE mood"), "42846");
  run(db, "ALTER TABLE t ALTER COLUMN m TYPE text");
  assert.deepStrictEqual(query(db, "SELECT m FROM t ORDER BY m"), [["happy"], ["ok"], ["sad"]]);
});
