import assert from "node:assert/strict";
import { test } from "node:test";
import { EngineError } from "../src/errors.ts";
import { intValue, nullValue, textValue } from "../src/value.ts";
import { memDb } from "./mem_db.ts";

test("execution stats observe ordinary prepared cursors and their meters", () => {
  const db = memDb();
  const s = db.session({ capturePlan: true, maxCost: 100000n, lifetimeMaxCost: 1000000n });
  const plain = db.session({ maxCost: 100000n });
  s.execute("CREATE TABLE t (id i32 PRIMARY KEY, v i32)");
  s.execute("INSERT INTO t VALUES (1,10),(2,20),(3,30)");
  for (const sql of [
    "SELECT id FROM t",
    "SELECT count(*),sum(v) FROM t",
    "SELECT count(*),sum(v) FROM t WHERE v>0",
    "SELECT v FROM t WHERE v>0 LIMIT 2",
    "SELECT x FROM (SELECT v+1 AS x FROM t WHERE v>0 LIMIT 4) d WHERE x>0 LIMIT 2",
    "SELECT id FROM t ORDER BY v LIMIT 2",
    "WITH a AS (SELECT id FROM t) SELECT id FROM a",
    "SELECT id FROM t UNION ALL SELECT id FROM t",
  ]) {
    const stmt = s.prepareStatement(sql);
    for (let i = 0; i < 2; i++) {
      const before = s.lifetimeCost();
      const rows = s.queryPrepared(stmt, []);
      assert.equal(rows.stats.complete, false);
      assert.equal(rows.stats.actualRows, 0);
      const initial = rows.stats.plan;
      const result = [...rows];
      rows.close();
      const stats = rows.stats;
      assert.equal(stats.complete, true);
      assert.equal(stats.actualRows, result.length);
      assert.equal(stats.actualCost, s.lifetimeCost() - before);
      assert.ok(stats.plan[0]!.estimatedCost > 0n);
      assert.ok(initial.every((node) => node.actualCost === 0n));
      assert.equal(stats.plan[0]!.actualCost, stats.actualCost);
      const profile = plain.query("EXPLAIN ANALYZE " + sql, []);
      assert.deepEqual(
        stats.plan.map((p) => [textValue(p.node), intValue(p.actualCost)]),
        [...profile].slice(1).map((row) => [row[1], row[5]]),
      );
      profile.close();
      const other = plain.queryPrepared(stmt, []);
      assert.deepEqual([...other], result);
      assert.equal(other.cost, stats.actualCost);
      assert.equal(other.stats.plan.length, 0);
      other.close();
    }
  }
  const sql = "SELECT id FROM t WHERE id = $1";
  const point = s.prepareStatement(sql);
  for (const value of [intValue(1n), nullValue(), intValue(3n), intValue(1n)]) {
    const read = s.queryPrepared(point, [value]);
    read.close();
    const explain = plain.query("EXPLAIN " + sql, [value]);
    assert.deepEqual(
      read.stats.plan.map((p) => [
        intValue(BigInt(p.depth)),
        textValue(p.node),
        textValue(p.detail),
        intValue(p.estimatedRows),
        intValue(p.estimatedCost),
      ]),
      [...explain],
    );
    explain.close();
  }
  const early = s.query("SELECT id FROM t", []);
  early[Symbol.iterator]().next();
  early.close();
  assert.equal(early[Symbol.iterator]().next().done, true);
  assert.equal(early.stats.complete, false);
  assert.equal(early.stats.actualRows, 1);
  s.setMaxCost(1n);
  const failed = s.query("SELECT sum(v) FROM t", []);
  assert.throws(
    () => [...failed],
    (e: unknown) => e instanceof EngineError && e.code() === "54P01",
  );
  assert.equal(failed.stats.complete, false);
  assert.equal(failed.stats.actualRows, 0);
  failed.close();
  s.close();
  plain.close();
  db.close();
});
