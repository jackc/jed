// What the corpus cannot express about TRUNCATE and the joined writes (spec/design/grammar.md §64,
// §65): page reclamation and the stored index trees of a file, seen by the integrity check, and an
// attached database. Mirrors impl/go/truncate_test.go.

import assert from "node:assert/strict";
import { mkdtempSync, rmSync, statSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import {
  attachMemory,
  createDatabase,
  type Database,
  openDatabase,
  verifyLivePages,
} from "../src/tooling.ts";
import { memDb } from "./mem_db.ts";

type Handle = Pick<Database, "execute" | "all">;

function fixture(db: Handle): void {
  db.execute("CREATE TABLE t (id serial PRIMARY KEY, a i32[], r i32range, u i32 UNIQUE, pad text)");
  db.execute("CREATE INDEX t_gin ON t USING gin (a)");
  db.execute("CREATE INDEX t_gist ON t USING gist (r)");
  db.execute("CREATE INDEX t_part ON t (u) WHERE u > 10");
  db.execute("CREATE INDEX t_expr ON t (left(pad, 1))");
}

function fill(db: Handle): void {
  for (let i = 1; i <= 40; i++) {
    db.execute(
      `INSERT INTO t (a, r, u, pad) VALUES (ARRAY[${i}, 7], i32range(${i}, ${i + 3}), ${i}, '${"P".repeat(600)}')`,
    );
  }
}

// count is the table's row count, by a full scan and through each index.
function count(db: Handle): number {
  const n = db.all("SELECT id FROM t").length;
  for (const where of [
    "a @> ARRAY[7]",
    "r && i32range(0, 100)",
    "u > 10 OR u <= 10",
    "left(pad, 1) >= 'P'",
  ]) {
    assert.equal(db.all(`SELECT id FROM t WHERE ${where}`).length, n, where);
  }
  return n;
}

function assertIntegrity(db: Database, name: string): void {
  assert.deepEqual(db.integrityCheck(name, { constraints: true }).findings, []);
}

test("TRUNCATE of a file frees pages and empties every index", () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-truncate-table-"));
  verifyLivePages.enabled = true;
  try {
    const path = join(dir, "t.jed");
    let db = createDatabase(path, { pageSize: 512, skipFsync: true });
    fixture(db);
    fill(db);
    db.execute("TRUNCATE t RESTART IDENTITY");
    fill(db);
    const size = statSync(path).size;
    for (let round = 0; round < 6; round++) {
      db.execute("TRUNCATE t");
      assert.equal(count(db), 0);
      fill(db);
    }
    // The pages one round frees serve the next.
    assert.ok(statSync(path).size <= 2 * size);

    const s = db.session();
    s.execute("BEGIN");
    s.execute("SAVEPOINT s");
    s.execute("TRUNCATE t RESTART IDENTITY");
    assert.equal(count(s), 0);
    s.execute("INSERT INTO t (a, r, u, pad) VALUES (ARRAY[7], i32range(1, 2), 1, 'Q')");
    s.execute("ROLLBACK TO s");
    assert.equal(count(s), 40);
    s.execute("TRUNCATE t");
    s.execute("INSERT INTO t (a, r, u, pad) VALUES (ARRAY[7], i32range(1, 2), 1, 'Q')");
    s.execute("COMMIT");
    s.close();
    db.close();

    db = openDatabase(path);
    assert.equal(count(db), 1);
    assertIntegrity(db, "main");
    db.close();
  } finally {
    verifyLivePages.enabled = false;
    rmSync(dir, { recursive: true, force: true });
  }
});

test("TRUNCATE and joined writes of an attachment", () => {
  const db = memDb();
  db.attach("aux", attachMemory(), false);
  db.execute("CREATE TABLE t (id i32 PRIMARY KEY, w i32)");
  db.execute("INSERT INTO t VALUES (1, 100), (2, 200)");
  db.execute("CREATE TABLE aux.t (id i32 PRIMARY KEY, u i32 UNIQUE)");
  db.execute("INSERT INTO aux.t SELECT g, g FROM generate_series(1, 40) g");
  const count = (): number => {
    const n = db.all("SELECT id FROM aux.t").length;
    assert.equal(db.all("SELECT id FROM aux.t WHERE u >= 1").length, n);
    return n;
  };

  db.execute("UPDATE aux.t AS x SET u = s.w FROM t s WHERE s.id = x.id");
  assert.equal(db.all("SELECT id FROM aux.t WHERE u >= 100").length, 2);
  const deleted = db.all(
    "DELETE FROM aux.t AS x USING t s WHERE s.id = x.id AND s.w = $1 RETURNING x.id",
    200,
  );
  assert.deepEqual(deleted, [{ id: 2n }]);
  assert.equal(count(), 39);

  // One statement over two databases.
  db.execute("TRUNCATE aux.t, t RESTART IDENTITY");
  assert.equal(count(), 0);
  assert.equal(db.all("SELECT id FROM t").length, 0);
  assertIntegrity(db, "main");
  assertIntegrity(db, "aux");
});
