import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { PathProfile } from "../src/execution_paths.ts";
import { createDatabase, EngineError, openDatabase } from "../src/tooling.ts";
import { intValue } from "../src/value.ts";
import { memDb } from "./mem_db.ts";

const limits = { maxCost: 500000n, lifetimeMaxCost: 5000000n, maxQueryMemoryBytes: 1048576n };
const vocabulary = new Set<string>(
  JSON.parse(
    readFileSync(new URL("../../../spec/design/execution-paths.json", import.meta.url), "utf8"),
  ),
);

test("window totals promote exactly and keep incomplete measurements unknown", () => {
  const log = new PathProfile();
  log.record("decode/integer", Number.MAX_SAFE_INTEGER, 0, 16);
  log.record("decode/integer", 2, 0);
  log.record("decode/integer", 2, 0, 8);
  assert.deepEqual(log.finish(), [
    {
      path: "decode/integer",
      calls: 3n,
      rows: BigInt(Number.MAX_SAFE_INTEGER) + 4n,
      materializedRows: 0n,
      decodedBytes: -1n,
    },
  ]);
});

test("cursor paths stay private until exhaustion and independent across prepared executions", () => {
  const db = memDb();
  const s = db.session({ ...limits, capturePaths: true });
  s.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
  s.execute("INSERT INTO t VALUES (1), (2), (3)");
  const probe = s.prepareStatement("SELECT id FROM t WHERE id=$1 LIMIT 1");
  const rows = s.queryPrepared(probe, [intValue(1n)]);
  const first = rows.stats;
  const iterator = rows[Symbol.iterator]();
  assert.equal(iterator.next().done, false);
  assert.deepEqual(rows.stats.paths, []);
  const other = s.queryPrepared(probe, [intValue(7n)]);
  assert.deepEqual([...other], []);
  other.close();
  assert.equal(other.stats.paths.find((p) => p.path === "scan/point")?.rows, 0n);
  assert.equal(iterator.next().done, true);
  rows.close();
  const stats = rows.stats;
  assert.deepEqual(stats.plan, []);
  assert.deepEqual(first.paths, []);
  const hit = stats.paths.find((p) => p.path === "scan/point");
  assert.equal(hit?.calls, 1n);
  assert.equal(hit?.rows, 1n);
  assert.ok(Object.isFrozen(hit) && Object.isFrozen(stats.paths));
  const early = s.query("SELECT id FROM t", []);
  early[Symbol.iterator]().next();
  early.close();
  assert.deepEqual(early.stats.paths, []);
  s.setMaxCost(1n);
  const failed = s.query("SELECT sum(id) FROM t", []);
  assert.throws(
    () => [...failed],
    (e: unknown) => e instanceof EngineError && e.code() === "54P01",
  );
  failed.close();
  assert.deepEqual(failed.stats.paths, []);
  assert.deepEqual(stats.paths, rows.stats.paths);
  s.close();
  db.close();
});

test("GIN integer postings cover the PK through OFFSET with both profiles enabled", () => {
  const db = memDb();
  const s = db.session({ ...limits, capturePlan: true, capturePaths: true });
  s.execute("CREATE TABLE d (id i32 PRIMARY KEY, tags i32[])");
  s.execute("INSERT INTO d SELECT g, ARRAY[g%7,g%11] FROM generate_series(1,100) g");
  s.execute("INSERT INTO d SELECT g, NULL FROM generate_series(101,1000) g");
  s.execute("CREATE INDEX d_tags ON d USING gin(tags)");
  const stmt = s.prepareStatement(
    "SELECT id FROM d WHERE tags && ARRAY[$1::i32,$2::i32] ORDER BY id DESC LIMIT 3 OFFSET 2",
  );
  const args = [intValue(1n), intValue(2n)];
  const plain = db.session(limits);
  const baseline = plain.queryPrepared(stmt, args);
  const values = [...baseline];
  baseline.close();
  const before = s.lifetimeCost();
  const r = s.queryPrepared(stmt, args);
  assert.deepEqual([...r], values);
  r.close();
  assert.equal(r.cost, baseline.cost);
  assert.equal(r.cost, s.lifetimeCost() - before);
  const scan = r.stats.paths.find((p) => p.path === "scan/covering");
  assert.equal(scan?.rows, 5n);
  assert.equal(scan?.materializedRows, 0n);
  s.close();
  plain.close();
  db.close();
});

test("path capture preserves packed execution, plans, charges and results", () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-paths-"));
  try {
    const file = join(dir, "t.jed");
    const seed = createDatabase(file, { skipFsync: true });
    const initial = seed.session();
    initial.execute("CREATE TABLE t (id i32 PRIMARY KEY, v i32, flag i32)");
    initial.execute("INSERT INTO t SELECT g,g%11,g%17 FROM generate_series(1,1000) g");
    initial.close();
    seed.close();
    const db = openDatabase(file, { skipFsync: true });
    const plan = db.session({ ...limits, capturePlan: true });
    const paths = db.session({ ...limits, capturePaths: true });
    const both = db.session({ ...limits, capturePaths: true, capturePlan: true });
    for (const sql of [
      "SELECT count(*), sum(v) FROM t WHERE v>=0",
      "SELECT v,count(*) FROM t GROUP BY v ORDER BY v",
      "SELECT v/4,count(*),sum(v) FROM t GROUP BY v/4 ORDER BY v/4",
      "SELECT v/4,count(*),sum(v) FROM t GROUP BY v/4 HAVING count(*)>300 ORDER BY v/4",
      "SELECT v/4,v%3,sum(v) FROM t GROUP BY v/4,v%3 ORDER BY v/4,v%3",
      "SELECT v/4,flag%7,sum(v) FROM t WHERE flag>0 AND v>=0 GROUP BY v/4,flag%7 ORDER BY v/4,flag%7",
      "SELECT CASE WHEN v=0 THEN 0 ELSE 12/v END,count(*),sum(v) FROM t GROUP BY 1 ORDER BY 1",
      "SELECT CASE WHEN flag>0 THEN v/2 END,count(*),sum(flag) FROM t GROUP BY 1 HAVING sum(flag)>0 ORDER BY sum(flag),1",
      "SELECT flag,CASE WHEN v<>0 THEN 120/v ELSE NULL END,count(*),sum(v) FROM t WHERE flag>=0 GROUP BY 1,2 ORDER BY 1,2",
      "SELECT v FROM t WHERE v>=0 LIMIT 5",
      "WITH c AS MATERIALIZED (SELECT id, v FROM t) SELECT sum(id) FROM c",
      "SELECT t.id, s.v FROM t JOIN t s ON t.id=s.id ORDER BY t.id LIMIT 4",
    ]) {
      const stmt = plan.prepareStatement(sql);
      const observe = (session: typeof plan) => {
        const before = session.lifetimeCost();
        const r = session.queryPrepared(stmt, []);
        const values = [...r];
        r.close();
        assert.equal(r.cost, session.lifetimeCost() - before);
        return { values, ...r.stats };
      };
      const base = observe(plan);
      const captured = observe(both);
      const alone = observe(paths);
      assert.deepEqual(base.paths, []);
      assert.deepEqual({ ...captured, paths: [] }, base, sql);
      assert.deepEqual(captured.paths, alone.paths, sql);
      assert.ok(captured.paths.length, sql);
      assert.deepEqual(observe(both), captured, sql);
      assert.equal(new Set(captured.paths.map((p) => p.path)).size, captured.paths.length);
      for (const p of captured.paths) {
        assert.ok(vocabulary.has(p.path), p.path);
        assert.ok(
          p.calls > 0n && p.rows >= -1n && p.materializedRows >= -1n && p.decodedBytes >= -1n,
        );
      }
      if (sql.startsWith("SELECT count")) {
        const packed = captured.paths.find((p) => p.path === "aggregate/packed");
        assert.equal(packed?.rows, 1000n);
        assert.equal(packed?.materializedRows, 0n);
        assert.ok(captured.paths.some((p) => p.path === "decode/integer" && p.decodedBytes > 0n));
      }
      if (sql.startsWith("SELECT v/4") || sql.includes("CASE WHEN")) {
        const packed = captured.paths.find((p) => p.path === "group/packed");
        assert.equal(packed?.rows, 1000n);
        assert.equal(packed?.materializedRows, 0n);
        assert.ok(!captured.paths.some((p) => p.path.startsWith("fallback/")));
        const decoded = captured.paths.find((p) => p.path === "decode/integer");
        assert.equal(decoded?.rows, sql.includes("flag") ? 2000n : 1000n, sql);
        assert.ok(decoded.decodedBytes > 0n, sql);
      }
    }
    plan.close();
    both.close();
    paths.close();
    db.close();
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
