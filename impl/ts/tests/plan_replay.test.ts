import assert from "node:assert/strict";
import { test } from "node:test";
import { EngineError } from "../src/errors.ts";
import { intValue } from "../src/value.ts";
import { memDb } from "./mem_db.ts";

const limits = { maxCost: 100_000n, lifetimeMaxCost: 1_000_000n };
const profiled = { ...limits, capturePlan: true };
const code = (state: string) => (err: unknown) =>
  err instanceof EngineError && err.code() === state;

test("replay snapshots requests and preserves profiles, prepared reuse and cost ceilings", () => {
  const db = memDb();
  const s = db.session(profiled);
  const plain = db.session(limits);
  s.execute("CREATE TABLE t (id bigint PRIMARY KEY, k bigint)");
  s.execute("INSERT INTO t SELECT i, i % 8 FROM generate_series(1,32) i");
  const sql = "SELECT count(*) FROM t a JOIN t b ON a.k=b.id";
  const natural = s.query(sql);
  const captured = natural.stats.planChoices;
  assert.equal(captured.length, 3);
  assert.ok(Object.isFrozen(captured));
  const expected = [...natural];
  const replay = s.prepareStatementWithPlan(sql, captured);
  for (let i = 0; i < 2; i++) {
    const rows = s.queryPrepared(replay);
    assert.deepEqual([...rows], expected);
    assert.deepEqual(rows.stats, natural.stats);
  }
  for (const method of ["hash full", "inl pk", "nested full"]) {
    const request = ["v1", "1 scan full", "2 " + method];
    const stmt = s.prepareStatementWithPlan(sql, request);
    request[1] = "2 * *";
    const chosen = s.queryPrepared(stmt);
    assert.deepEqual([...chosen], expected);
    assert.deepEqual(chosen.stats.planChoices, ["v1", "1 scan full", "2 " + method]);
    const uncaptured = plain.queryPrepared(stmt);
    assert.deepEqual([...uncaptured], expected);
    assert.deepEqual(uncaptured.stats.planChoices, []);
    assert.equal(uncaptured.cost, chosen.cost);
  }
  const nested = s.prepareStatementWithPlan(sql, ["v1", "1 * *", "2 nested full"]);
  plain.setMaxCost(200n);
  assert.throws(() => [...plain.queryPrepared(nested)], code("54P01"));
  const short = db.session({ maxCost: 100_000n, lifetimeMaxCost: 200n });
  assert.throws(() => [...short.queryPrepared(nested)], code("54P02"));
  short.close();
  s.close();
  plain.close();
  db.close();
});

test("replay constrains DP and greedy starts ahead of connected-extension pruning", () => {
  const db = memDb();
  const s = db.session(profiled);
  s.execute("CREATE TABLE t (id bigint PRIMARY KEY)");
  s.execute("INSERT INTO t VALUES (1),(2),(3)");
  for (const count of [3, 9]) {
    let sql = "SELECT count(*) FROM t t1";
    for (let i = 2; i <= count; i++) sql += ` JOIN t t${i} ON t${i - 1}.id=t${i}.id`;
    const prefix = ["v1", "3 * *", "1 nested full", "2 inl@1 pk"];
    const rows = s.queryPrepared(s.prepareStatementWithPlan(sql, prefix));
    assert.deepEqual([...rows], [[intValue(3n)]]);
    assert.deepEqual(rows.stats.planChoices.slice(1, 4), [
      "3 scan full",
      "1 nested full",
      "2 inl@1 pk",
    ]);
    assert.equal(rows.stats.planChoices.length, count + 1);
    const replay = s.queryPrepared(s.prepareStatementWithPlan(sql, rows.stats.planChoices));
    assert.deepEqual([...replay], [[intValue(3n)]]);
    assert.deepEqual(replay.stats, rows.stats);
    const invalid = s.prepareStatementWithPlan(sql, [...prefix.slice(0, 3), "2 inl@3 pk"]);
    assert.throws(() => s.queryPrepared(invalid), /22023: plan request unavailable at step 3/);
  }
  s.close();
  db.close();
});

test("replay binds before rejecting unavailable partial indexes and rechecks DDL", () => {
  const db = memDb();
  const s = db.session(profiled);
  s.execute("CREATE TABLE t (id i32 PRIMARY KEY, amt i32, n i32)");
  s.execute("INSERT INTO t VALUES (1,10,7),(2,-2,7)");
  s.execute('CREATE INDEX "by n" ON t(n) WHERE amt > 0');
  const sql = "SELECT id FROM t WHERE amt > $1 AND n = 7";
  const request = ["v1", "1 scan btree:by n"];
  const stmt = s.prepareStatementWithPlan(sql, request);
  const run = () => {
    const rows = s.queryPrepared(stmt, [intValue(1n)]);
    assert.deepEqual([...rows], [[intValue(1n)]]);
    assert.deepEqual(rows.stats.planChoices, request);
  };
  run();
  assert.throws(() => s.queryPrepared(stmt, [intValue(-4n)]), code("22023"));
  run();
  s.execute('DROP INDEX "by n"');
  assert.throws(run, /22023: plan request unavailable at step 1/);
  const byPK = "SELECT id FROM t ORDER BY id DESC LIMIT 1";
  const reverse = s.query(byPK);
  assert.deepEqual(reverse.stats.planChoices, ["v1", "1 reverse full"]);
  assert.deepEqual([...reverse], [[intValue(2n)]]);
  assert.throws(
    () => s.queryPrepared(s.prepareStatementWithPlan(byPK, ["v1", "1 scan full"])),
    code("22023"),
  );
  s.execute("CREATE INDEX by_amt ON t (amt)");
  const ordered = "SELECT id FROM t WHERE amt IN (10, -2) ORDER BY amt";
  const intervals = ["v1", "1 scan index_interval:by_amt"];
  const rows = s.queryPrepared(s.prepareStatementWithPlan(ordered, intervals));
  assert.deepEqual(rows.stats.planChoices, intervals);
  assert.deepEqual([...rows], [[intValue(2n)], [intValue(1n)]]);
  const orderOnly = s.queryPrepared(
    s.prepareStatementWithPlan("SELECT id FROM t ORDER BY amt LIMIT 1", [
      "v1",
      "1 scan btree:by_amt",
    ]),
  );
  assert.deepEqual(orderOnly.stats.planChoices, ["v1", "1 scan btree:by_amt"]);
  assert.deepEqual([...orderOnly], [[intValue(2n)]]);
  s.close();
  db.close();
});

test("replay is strict even with capture disabled and invalid requests poison open transactions", () => {
  const db = memDb();
  const s = db.session(limits);
  s.execute("CREATE TABLE t (id bigint PRIMARY KEY)");
  const sql = "SELECT id FROM t";
  for (const request of [
    [],
    ["v1"],
    ["v2", "1 * *"],
    ["v1", "1 * *", "1 * *"],
    ["v1", "01 * *"],
    ["v1", "65 * *"],
    ["v1", "1 inl@64 *"],
    ["v1", "1 typo *"],
    ["v1", "1 * btree:"],
    ["v1", "1 * btree:x\0"],
    ["v1", "1 * btree:\ud800"],
    ["v1", "1 * btree:" + "é".repeat(8200)],
  ])
    assert.throws(() => s.prepareStatementWithPlan(sql, request), /22023: invalid plan request/);
  const prepare = (q: string) => s.prepareStatementWithPlan(q, ["v1", "1 * *"]);
  for (const q of [
    "DELETE FROM t",
    "SELECT nextval('seq')",
    "VALUES (1)",
    "SELECT 1 UNION SELECT 2",
    "EXPLAIN SELECT 1",
    "WITH a AS (SELECT id FROM t) SELECT * FROM a",
  ])
    assert.throws(() => prepare(q), code("0A000"));
  for (const q of [
    "SELECT 1",
    "SELECT * FROM (SELECT id FROM t) a",
    "SELECT * FROM generate_series(1,2) g",
    "SELECT * FROM t a LEFT JOIN t b ON a.id=b.id",
  ])
    assert.throws(() => s.queryPrepared(prepare(q)), code("0A000"));
  const wrong = s.prepareStatementWithPlan(sql, ["v1", "1 * *", "2 * *"]);
  assert.throws(() => s.queryPrepared(wrong), /22023: plan request unavailable at step 2/);
  s.execute("BEGIN");
  assert.throws(() => s.prepareStatementWithPlan(sql, []), code("22023"));
  assert.throws(() => s.query(sql), code("25P02"));
  s.execute("ROLLBACK");
  s.close();
  db.close();
});

test("only the root is constrained and a changed view cannot turn replay into a write", () => {
  const db = memDb();
  const s = db.session(profiled);
  s.execute("CREATE TABLE t (id bigint PRIMARY KEY)");
  s.execute("INSERT INTO t VALUES (1),(2)");
  const subquery =
    "SELECT count(*) FROM t a JOIN t b ON a.id=b.id WHERE a.id=(SELECT max(id) FROM t)";
  const request = ["v1", "2 scan full", "1 hash full"];
  const rows = s.queryPrepared(s.prepareStatementWithPlan(subquery, request));
  assert.deepEqual(rows.stats.planChoices, request);
  assert.deepEqual([...rows], [[intValue(1n)]]);
  const where = "SELECT count(*) FROM t a, t b, t c WHERE a.id=b.id AND b.id=c.id";
  const probes = ["v1", "1 scan full", "2 inl@where pk", "3 inl@where pk"];
  const joins = s.queryPrepared(s.prepareStatementWithPlan(where, probes));
  assert.deepEqual(joins.stats.planChoices, probes);
  assert.deepEqual([...joins], [[intValue(2n)]]);
  const stmt = s.prepareStatementWithPlan("SELECT id FROM t", ["v1", "1 * *"]);
  assert.equal([...s.queryPrepared(stmt)].length, 2);
  s.execute("DROP TABLE t");
  s.execute("CREATE SEQUENCE seq");
  s.execute("CREATE VIEW t AS SELECT nextval('seq') AS id");
  assert.throws(() => s.queryPrepared(stmt), code("0A000"));
  assert.deepEqual([...s.query("SELECT nextval('seq')")], [[intValue(1n)]]);
  s.close();
  db.close();
});
