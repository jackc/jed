import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { PathProfile } from "../src/execution_paths.ts";
import { createDatabase, EngineError, laneCeiling, openDatabase } from "../src/tooling.ts";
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
    (e: unknown) => e instanceof EngineError && e.code === "54P01",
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

test("covered B-tree walks report the entries decoded through OFFSET or the endpoint", () => {
  const db = memDb();
  const s = db.session({ ...limits, capturePlan: true, capturePaths: true });
  s.execute("CREATE TABLE t (id i32 PRIMARY KEY, k i32)");
  s.execute("INSERT INTO t SELECT g, g % 64 FROM generate_series(1,2048) g");
  s.execute("CREATE INDEX by_k ON t(k)");
  s.execute("ANALYZE t");
  for (const [sql, hits] of [
    ["SELECT id FROM t WHERE k = 1 LIMIT 2 OFFSET 3", 5n],
    ["SELECT id FROM t ORDER BY k DESC LIMIT 2 OFFSET 3", 5n],
    ["SELECT min(k) FROM t", 1n],
  ] as const) {
    const r = s.query(sql, []);
    Array.from(r);
    r.close();
    const scan = r.stats.paths.find((p) => p.path === "scan/covering");
    assert.equal(scan?.rows, hits, sql);
    assert.equal(scan?.materializedRows, hits, sql);
  }
  s.close();
  db.close();
});

test("exact integer index folds retain no input rows with both profiles enabled", () => {
  const db = memDb();
  const plain = db.session(limits);
  plain.execute("CREATE TABLE t (id bigint PRIMARY KEY, k bigint, v bigint)");
  plain.execute("INSERT INTO t SELECT g, g % 64, g * 10000 FROM generate_series(1,2048) g");
  plain.execute("CREATE INDEX by_k ON t(k)");
  plain.execute("ANALYZE t");
  const both = db.session({
    ...limits,
    maxQueryMemoryBytes: 512n,
    capturePlan: true,
    capturePaths: true,
  });
  for (const [col, path] of [
    ["id", "scan/covering"],
    ["v", "scan/index"],
  ]) {
    const stmt = both.prepareStatement(
      `SELECT count(*),count(${col}),min(${col}),max(${col}),sum(${col}),sum(${col})
       FROM t WHERE k=$1`,
    );
    const args = [intValue(1n)];
    const baseline = plain.queryPrepared(stmt, args);
    const values = [...baseline];
    baseline.close();
    const before = both.lifetimeCost();
    const r = both.queryPrepared(stmt, args);
    assert.deepEqual([...r], values);
    r.close();
    assert.equal(r.cost, baseline.cost);
    assert.equal(r.cost, both.lifetimeCost() - before);
    const scan = r.stats.paths.find((p) => p.path === path);
    assert.equal(scan?.rows, 32n);
    assert.equal(scan?.materializedRows, 0n);
    const filter = r.stats.plan.find((p) => p.node === "Filter")!;
    assert.equal(filter.actualRows, 32n);
    assert.equal(filter.actualCost, r.stats.plan.at(-1)!.actualCost);
  }
  both.close();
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
    const expressions = [
      "SELECT sum(-((id*65537::i64)%257::i64)),min(v*flag-(id*3)),max(coalesce(v,1/(id-1))) FROM t WHERE flag<9",
      "SELECT v,count((id*3::i64)%5::i64),sum((v*3::i64)%7::i64-(id*flag)%47) FROM t WHERE flag<9 GROUP BY v ORDER BY v",
    ];
    const groupedReaders = [
      "WITH c AS MATERIALIZED (SELECT v,flag FROM t) SELECT v/4 AS k,count(*),sum(flag) FROM c GROUP BY v/4 HAVING sum(flag)>0 ORDER BY k",
      "WITH c AS MATERIALIZED (SELECT id,v*flag AS v FROM t ORDER BY id LIMIT 800 OFFSET 120) SELECT (id%257)*4096 AS k,count(*),sum(v+id) FROM c WHERE v>=0 GROUP BY 1 ORDER BY 1",
      "WITH c AS MATERIALIZED (SELECT id,v,flag FROM t) SELECT (k%257)*4096 AS bucket,count(*),sum(x) FROM (SELECT id AS k,v*flag AS x FROM c) s GROUP BY 1 ORDER BY 1",
      "WITH c AS (SELECT id,v*flag AS v FROM t ORDER BY id LIMIT 800 OFFSET 120) SELECT (id%257)*4096 AS k,count(*),sum(v+id) FROM c WHERE v>=0 GROUP BY 1 ORDER BY 1",
      "WITH c AS MATERIALIZED (SELECT id,v,v*flag AS p FROM t WHERE v>=0 ORDER BY id DESC LIMIT 800 OFFSET 120) SELECT (k%59)*4096 AS bucket,count(*),sum(x) FROM (SELECT id AS k,p*2+v AS x FROM c) s GROUP BY 1 ORDER BY 1",
      "WITH c AS MATERIALIZED (SELECT v,flag FROM t) SELECT '東京'||v::text,count(*),count(flag),sum(flag),min(flag),max(flag) FROM c GROUP BY 1 ORDER BY 1 LIMIT 10",
    ];
    for (const sql of [
      ...groupedReaders,
      ...expressions,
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
      if (expressions.includes(sql)) {
        const grouped = sql === expressions[1];
        const kind = grouped ? "group" : "aggregate";
        const typed = captured.paths.find((p) => p.path === kind + "/typed");
        assert.equal(typed?.rows, 1000n, sql);
        assert.equal(typed.materializedRows, 0n, sql);
        const ordinary = db.session({ ...limits, capturePlan: true, capturePaths: true });
        try {
          if (grouped) ordinary.setWorkMem(1);
          else laneCeiling.off = true;
          const alt = observe(ordinary);
          if (grouped) assert.ok(alt.paths.some((p) => p.path === "group/column" && p.rows > 0n));
          assert.deepEqual({ ...alt, paths: [] }, base, sql);
        } finally {
          laneCeiling.off = false;
          ordinary.close();
        }
      }
      if (groupedReaders.includes(sql)) {
        const typed = captured.paths.find((p) => p.path === "group/typed");
        assert.equal(typed?.materializedRows, 0n, sql);
        assert.ok(!captured.paths.some((p) => p.path.startsWith("fallback/")), sql);
      }
      if (sql === groupedReaders[1] || sql === groupedReaders[5]) {
        // The original and filtered spools each fit (800 × 96 bytes).
        // Appending the computed key requires 800 × 128 bytes and spills.
        // For text, 1000 × 128 bytes fit. The repeated UTF-8 payloads
        // must still force a spill even though only eleven groups survive.
        const small = db.session({ ...limits, capturePlan: true, capturePaths: true });
        small.setWorkMem(sql === groupedReaders[1] ? 90000 : 133000);
        const spilled = observe(small);
        assert.ok(
          spilled.paths.some((p) => p.path === "group/row"),
          sql,
        );
        assert.deepEqual({ ...spilled, paths: [] }, base, sql);
        small.close();
      }
      if (sql === groupedReaders[4]) {
        // Reverse batches cross leaf boundaries. The equivalent forward
        // window must select the same positions for both uses of v.
        const forward = plan.query(
          sql.replace("DESC LIMIT 800 OFFSET 120", "LIMIT 800 OFFSET 80"),
          [],
        );
        assert.deepEqual(captured.values, [...forward], sql);
        forward.close();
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

test("projected integer reductions keep typed paths across aliases and sealed blocks", (t) => {
  const dir = mkdtempSync(join(tmpdir(), "jed-paths-exact-"));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const file = join(dir, "s.jed");
  const seed = createDatabase(file, { skipFsync: true });
  const initial = seed.session();
  initial.execute("CREATE TABLE s(id i32 PRIMARY KEY, k i32, v i64)");
  // Inputs are safe integers. Each non-null group's total must widen
  // before finalization, and successive blocks have different values.
  initial.execute(`INSERT INTO s SELECT g,CASE WHEN g%11<>0 THEN g%4 END,
    CASE WHEN g%4<>3 AND g%7<>0 THEN 100000000000000::i64+g END
    FROM generate_series(1,1024) g`);
  initial.close();
  seed.close();
  const db = openDatabase(file, { skipFsync: true });
  const typed = db.session({ ...limits, capturePaths: true, capturePlan: true });
  const small = db.session({ ...limits, capturePaths: true, capturePlan: true });
  small.setWorkMem(256);
  // A NULL group and zero share a cache bucket. The original key and
  // two aliases of v need just two decoded columns across all stages.
  const shared = [
    "SELECT k,sum(x+y),avg(x),min(y) FROM (SELECT g AS k,v AS x,v AS y FROM (SELECT v,k AS g FROM s LIMIT 1024) p) d GROUP BY k ORDER BY k",
    "WITH d AS MATERIALIZED (SELECT v AS x,k,v AS y FROM s) SELECT k,sum(x+y),avg(x),min(y) FROM d GROUP BY k ORDER BY k",
    "WITH d AS MATERIALIZED (SELECT v AS x,k,v AS y FROM s) SELECT k,sum(x),avg(y),count(y),min(x) FROM d GROUP BY k ORDER BY k",
    "WITH d AS MATERIALIZED (SELECT k,v FROM s) SELECT k,sum(x),avg(y),count(y),min(x) FROM (SELECT v AS x,k,v AS y FROM d) p GROUP BY k ORDER BY k",
  ];
  const queries = [
    ...shared,
    "SELECT k,sum(v)::i64,avg(v),count(v),min(v),max(v),avg(k) FROM (SELECT k,v FROM s WHERE k>0) d GROUP BY k ORDER BY k",
    "WITH d AS NOT MATERIALIZED (SELECT v AS x,k AS g FROM s LIMIT 900) SELECT k,sum(v+v)::i64,count(*) FROM (SELECT g AS k,x AS v FROM d WHERE g>0) p GROUP BY k ORDER BY k",
    "WITH d AS MATERIALIZED (SELECT k,v FROM s) SELECT k,sum(v+v)::i64,count(*) FROM d GROUP BY k ORDER BY k",
    "WITH d AS MATERIALIZED (SELECT v AS x,k AS g FROM s) SELECT k,sum(v)::i64,avg(v),count(v),min(v),max(v) FROM (SELECT g AS k,x AS v FROM d WHERE g>0) p GROUP BY k ORDER BY k",
    "SELECT sum(v)::i64,avg(v),count(v),count(*) FROM (SELECT v FROM s WHERE k>0) d",
    "WITH d AS MATERIALIZED (SELECT v FROM s) SELECT sum(v)::i64,avg(v),count(v),count(*) FROM d",
    "WITH d AS MATERIALIZED (SELECT v FROM s WHERE k>5) SELECT sum(v),avg(v),count(*) FROM d",
  ];
  for (const sql of queries) {
    const stmt = typed.prepareStatement(sql);
    const observe = (s: typeof typed) => {
      const before = s.lifetimeCost();
      const r = s.queryPrepared(stmt, []);
      const values = [...r];
      r.close();
      assert.equal(r.cost, s.lifetimeCost() - before);
      return { values, ...r.stats };
    };
    const a = observe(typed);
    const kind = sql.includes("GROUP BY") ? "group" : "aggregate";
    assert.equal(a.paths.find((p) => p.path === kind + "/typed")?.materializedRows, 0n, sql);
    if (shared.includes(sql))
      assert.equal(a.paths.find((p) => p.path === "decode/integer")?.rows, 2048n, sql);
    if (shared.includes(sql) && sql.startsWith("WITH"))
      assert.equal(a.paths.find((p) => p.path === "group/typed")?.calls, 4n, sql);
    assert.ok(!a.paths.some((p) => p.path.startsWith("fallback/")), sql);
    const b = observe(small);
    if (kind === "group")
      assert.ok(
        b.paths.some((p) => p.path === "fallback/group"),
        sql,
      );
    assert.deepEqual({ ...a, paths: [] }, { ...b, paths: [] }, sql);
  }
  typed.close();
  small.close();
  db.close();
});

test("byte hash collisions and mixed typed keys agree with spill under both ceilings", () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-paths-bytes-"));
  try {
    const file = join(dir, "t.jed");
    const seed = createDatabase(file, { skipFsync: true });
    const initial = seed.session();
    initial.execute("CREATE TABLE r(id integer PRIMARY KEY,u uuid,b bytea)");
    // Both ASCII keys hash to 0x5e4daa9d in the byte slot. The empty
    // body and NULL also have equal logical payload but distinct keys.
    initial.execute(`INSERT INTO r SELECT g,md5((g%17)::text)::uuid,
      CASE g%5 WHEN 1 THEN 'costarring'::bytea WHEN 2 THEN 'liquid'::bytea
      WHEN 3 THEN ''::bytea WHEN 4 THEN decode('00ff00','hex') END
      FROM generate_series(1,1000) g`);
    initial.close();
    seed.close();
    const db = openDatabase(file, { skipFsync: true });
    const typed = db.session({ ...limits, capturePlan: true, capturePaths: true });
    const spilled = db.session({ ...limits, capturePlan: true, capturePaths: true });
    spilled.setWorkMem(1024);
    for (const sql of [
      "SELECT b,count(*),count(b),sum(id) FROM r GROUP BY b ORDER BY b",
      "SELECT u,count(*) FROM r GROUP BY u ORDER BY u",
      "SELECT b,u,id%3,count(b),sum(id) FROM r WHERE id>2 GROUP BY b,u,id%3 HAVING count(*)>1 ORDER BY b,u,id%3",
    ]) {
      const observe = (s: typeof typed) => {
        const rows = s.query(sql, []);
        const values = [...rows];
        rows.close();
        return { values, ...rows.stats };
      };
      const a = observe(typed);
      const b = observe(spilled);
      assert.equal(a.paths.find((p) => p.path === "group/typed")?.materializedRows, 0n, sql);
      assert.ok(!a.paths.some((p) => p.path.startsWith("fallback/")), sql);
      assert.ok(
        b.paths.some((p) => p.path === "fallback/group"),
        sql,
      );
      assert.deepEqual({ ...a, paths: [] }, { ...b, paths: [] }, sql);
    }
    typed.close();
    spilled.close();
    db.close();
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("typed floating groups agree with the ordinary spill path under both ceilings", () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-paths-floats-"));
  try {
    const file = join(dir, "t.jed");
    const seed = createDatabase(file, { skipFsync: true });
    const initial = seed.session();
    initial.execute(
      "CREATE TABLE r(id integer PRIMARY KEY,k integer,v integer,x real,y double precision)",
    );
    initial.execute(
      "INSERT INTO r SELECT g,g%13,g%17,CASE WHEN g%11=0 THEN NULL ELSE (g%17-9)::real END,CASE WHEN g%7=0 THEN NULL ELSE (g%11-6)::double precision END FROM generate_series(1,1000) g",
    );
    initial.execute(
      "INSERT INTO r VALUES (1001,0,1,'Infinity','NaN'),(1002,0,2,'-Infinity','-0'),(1003,1,NULL,'NaN','Infinity'),(1004,2,9,NULL,'-Infinity'),(1005,13,NULL,NULL,NULL)",
    );
    initial.close();
    seed.close();
    const db = openDatabase(file, { skipFsync: true });
    const typed = db.session({ ...limits, capturePlan: true, capturePaths: true });
    const spilled = db.session({ ...limits, capturePlan: true, capturePaths: true });
    spilled.setWorkMem(1024);
    const packed = [
      "SELECT k,count(x),sum(x),avg(x),min(x),max(x),count(y),sum(y),avg(y),min(y),max(y) FROM r GROUP BY k ORDER BY k",
      "SELECT k,count(x::f64+y),sum(x::f64+y),avg(x::f64+y),min(x::f64+y),max(x::f64+y) FROM r WHERE v<8 GROUP BY k ORDER BY k",
      "SELECT k,count(*),sum(x),avg(y),min(x),max(y),sum(v) FROM r WHERE v<3 GROUP BY k ORDER BY k",
      "SELECT k,max(y),count(x),min(y),avg(x),count(y),sum(x) FROM r WHERE id>=13 AND x>=-4.5::real GROUP BY k ORDER BY k",
    ];
    const whole = [
      "SELECT count(x*x),sum(x*x),avg(x*x),min(x*x),max(x*x) FROM r",
      "SELECT count(*),sum(y),avg(y),min(y),max(y) FROM r WHERE y>=0.0",
      "SELECT min(x),max(x) FROM r WHERE x>=0.1",
    ];
    for (const sql of [
      ...packed,
      ...whole,
      "SELECT (k/2%3)::text,k,count(*),count(v),sum(v),min(v),max(v) FROM r GROUP BY 1,2 ORDER BY 1,2",
      "SELECT lower('TAG'||k::text)||'東京',sum(v) FROM r GROUP BY 1 ORDER BY 1",
      "SELECT y::text,count(*),sum(v) FROM r GROUP BY 1 ORDER BY 1",
      "SELECT k::text,count(*),sum(z) FROM (SELECT k,v+1 AS z FROM r) d GROUP BY 1 ORDER BY 1",
      "WITH c AS MATERIALIZED (SELECT k,v FROM r) SELECT v::text,count(*),sum(k) FROM c GROUP BY 1 ORDER BY 1",
      "WITH c AS MATERIALIZED (SELECT k,v FROM r ORDER BY id LIMIT 900 OFFSET 10) SELECT (k/2)::text,count(*),sum(v) FROM c WHERE v>=3 GROUP BY 1 ORDER BY 1",
      "WITH c AS MATERIALIZED (SELECT k,y FROM r) SELECT k,count(y),sum(y),avg(y),min(y),max(y) FROM c GROUP BY k ORDER BY k",
      "WITH c AS MATERIALIZED (SELECT k,v,x,y FROM r) SELECT k,count(*),sum(x),avg(y),min(x),max(y),sum(v) FROM c GROUP BY k ORDER BY k LIMIT 10",
      "WITH c AS MATERIALIZED (SELECT y,v,k,x FROM r) SELECT k,sum(v*3),sum(x::f64+y),count(x) FROM c GROUP BY k ORDER BY k",
      "WITH c AS MATERIALIZED (SELECT k,v,x,x AS a FROM r ORDER BY id DESC LIMIT 900 OFFSET 20) SELECT k,count(a),avg(x),sum(a),sum(v) FROM c GROUP BY k ORDER BY k",
      "WITH c AS MATERIALIZED (SELECT k,y FROM r) SELECT k,count(z),sum(z),avg(z),min(z),max(z) FROM (SELECT k,y+y AS z FROM c) d GROUP BY k ORDER BY k",
      "SELECT k,count(z),sum(z),avg(z),min(z),max(z) FROM (SELECT k,y+y AS z FROM r) d GROUP BY k ORDER BY k",
      "SELECT k,j,count(*),sum(v),min(v),max(v) FROM (SELECT id%13 AS k,id%7 AS j,x*x+y AS v FROM r) d GROUP BY k,j ORDER BY k,j",
    ]) {
      const observe = (s: typeof typed) => {
        const rows = s.query(sql, []);
        const values = [...rows];
        rows.close();
        return { values, ...rows.stats };
      };
      const a = observe(typed);
      // An ungrouped reduction cannot spill. Force its ordinary row
      // implementation for comparison, keeping both ceilings active.
      laneCeiling.off = whole.includes(sql);
      let b: typeof a;
      try {
        b = observe(spilled);
      } finally {
        laneCeiling.off = false;
      }
      const path = packed.includes(sql)
        ? "group/packed"
        : whole.includes(sql)
          ? "aggregate/typed"
          : "group/typed";
      assert.equal(a.paths.find((p) => p.path === path)?.materializedRows, 0n, sql);
      assert.ok(!a.paths.some((p) => p.path.startsWith("fallback/")), sql);
      assert.deepEqual({ ...a, paths: [] }, { ...b, paths: [] }, sql);
    }
    typed.close();
    spilled.close();
    db.close();
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
