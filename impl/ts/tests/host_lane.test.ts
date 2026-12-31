// Lane kernels (spec/design/extensibility.md §4.2.1 "Lane kernels", layout-classes.md §13.6) — the
// host seams the corpus cannot see: which rows a lane kernel is called with, that its rows, cost and
// errors equal a single-row kernel's at the in-hand and pulled sites, how a failure that names no row
// (a plain throw, an out-of-range HostLaneError row) is raised, the 22023 registration refusal, and
// the round trip of every lane form, with the carrier values a lane holds. Mirrors
// impl/go/host_lane_test.go.

import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { type Meter, queryMemoryPeak } from "../src/cost.ts";
import { FoldCharges, HostBatch } from "../src/host_batch.ts";
import { HostLaneScratch, PackedInput } from "../src/host_lane.ts";
import {
  createDatabase,
  createMemoryDatabase,
  EngineError,
  Environment,
  type EnvironmentBuilder,
  type FixedLane,
  type HostFunctionSpec,
  type HostLaneKernel,
  HostLaneError,
  type HostTypeSpec,
  type LaneOut,
  type VarLane,
} from "../src/lib.ts";
import type { Session } from "../src/shared.ts";
import { intValue, render, textValue, type Value } from "../src/value.ts";
import { queryOutcome } from "./util.ts";

function dbExt(environment: Environment, stmts: string[] = []): Session {
  const s = createMemoryDatabase({ environment }).session();
  for (const stmt of stmts) s.execute(stmt);
  return s;
}

function rowsOf(s: Session, sql: string): Value[][] {
  const o = queryOutcome(s, sql);
  if (o.kind !== "query") throw new Error(`expected a query result for ${sql}`);
  return o.rows;
}

function oneVal(s: Session, sql: string): Value {
  const rows = rowsOf(s, sql);
  assert.equal(rows.length, 1, sql);
  return rows[0]![0]!;
}

function show(v: Value): string {
  return v.kind === "null" ? "NULL" : render(v);
}

// errOf is the EngineError fn throws, or null.
function errOf(fn: () => unknown): EngineError | null {
  try {
    fn();
  } catch (e) {
    if (e instanceof EngineError) return e;
    throw e;
  }
  return null;
}

function batchRun(s: Session, sql: string): string {
  try {
    const o = queryOutcome(s, sql);
    if (o.kind === "statement") return `affected ${o.rowsAffected} cost ${o.cost}`;
    return `rows ${JSON.stringify(o.rows.map((r) => r.map(show)))} cost ${o.cost}`;
  } catch (e) {
    if (e instanceof EngineError) return `error ${e.code} ${e.message}`;
    throw e;
  }
}

function siteRun(s: Session, sql: string, after: string): string {
  let r = batchRun(s, sql);
  if (after !== "") r += ` | ${batchRun(s, after)}`;
  return r;
}

function largest(sizes: number[]): number {
  return sizes.reduce((m, n) => Math.max(m, n), 0);
}

// host_twice(i64) -> i64 as a LANE kernel: doubles each row; fails at the row whose value is failAt
// with a HostLaneError naming it.
function twiceLane(calls: number[], failAt: bigint | null, error?: EngineError): HostFunctionSpec {
  return {
    name: "host_twice",
    argTypes: ["i64"],
    result: "i64",
    laneKernel: (_ctx, args, out) => {
      const a = args[0] as BigInt64Array;
      const o = out as BigInt64Array;
      calls.push(a.length);
      for (let i = 0; i < a.length; i++) {
        if (a[i] === failAt) {
          throw new HostLaneError(
            i,
            error ?? new EngineError("invalid_parameter_value", `host_twice refuses ${a[i]}`),
          );
        }
        o[i] = a[i]! * 2n;
      }
    },
    volatility: "immutable",
    cost: 5n,
  };
}

// The same function as a SINGLE-ROW kernel — the batch-of-one reference.
function twiceRow(failAt: bigint | null): HostFunctionSpec {
  return {
    name: "host_twice",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, args) => {
      const x = (args[0] as { kind: "int"; int: bigint }).int;
      if (x === failAt) throw new EngineError("invalid_parameter_value", `host_twice refuses ${x}`);
      return intValue(x * 2n);
    },
    volatility: "immutable",
    cost: 5n,
  };
}

// A table t(id i64 PRIMARY KEY, a i64) of n rows (g, g), with a NULL where g % 10 = 0.
function batchDb(f: HostFunctionSpec, n: number): Session {
  const b = Environment.builder();
  b.registerFunction(f);
  return dbExt(b.build(), [
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
    `INSERT INTO t SELECT g, CASE WHEN g % 10 = 0 THEN NULL ELSE g END FROM generate_series(1, ${n}) AS g`,
  ]);
}

// The path counters cannot tell if a typed fold called the lane once
// per row. Only the positive half of the 64 hits reaches the callback.
test("computed lane inputs", () => {
  const calls: number[] = [];
  const b = Environment.builder();
  b.registerFunction(twiceLane(calls, null));
  const db = createMemoryDatabase({ environment: b.build() });
  const s = db.session({ maxCost: 1_000_000n, lifetimeMaxCost: 2_000_000n });
  try {
    s.execute("CREATE TABLE t(id i32 PRIMARY KEY,k i32 NOT NULL,a i64 NOT NULL)");
    s.execute("INSERT INTO t SELECT g,g%256,(g-2048)::i64 FROM generate_series(1,4096) g");
    const fold = "SELECT k%2,sum(host_twice(a*2+k)) FILTER (WHERE a>0),count(*) FROM";
    const check = (sql: string) => {
      calls.length = 0;
      assert.equal(rowsOf(s, sql).length, 2, sql);
      assert.equal(
        calls.reduce((n, size) => n + size, 0),
        32,
        sql,
      );
      assert.ok(largest(calls) > 1, sql);
    };
    const direct = `${fold} t WHERE k>=252 GROUP BY k%2`;
    check(direct);
    check(`WITH p AS MATERIALIZED (SELECT a,k FROM t WHERE k>=252) ${fold} p GROUP BY k%2`);
    for (const ddl of ["CREATE INDEX by_k ON t(k)", "CREATE INDEX by_ka ON t(k,a)"]) {
      s.execute(ddl);
      s.execute("ANALYZE t");
      check(direct);
    }
  } finally {
    s.close();
    db.close();
  }
});

test("joined lane inputs preserve duplicates, independent filters and strict NULLs", () => {
  const calls: number[] = [];
  const inputs: bigint[] = [];
  const b = Environment.builder();
  const twice = twiceLane(calls, null);
  b.registerFunction({
    ...twice,
    laneKernel: (ctx, args, out, n) => {
      inputs.push(...(args[0] as BigInt64Array));
      twice.laneKernel!(ctx, args, out, n);
    },
  });
  const db = createMemoryDatabase({ environment: b.build() });
  const s = db.session({ maxCost: 1_000_000n, lifetimeMaxCost: 2_000_000n, capturePaths: true });
  try {
    s.execute("CREATE TABLE s(id i32 PRIMARY KEY, k i32, v i64)");
    s.execute("CREATE TABLE d(id i32 PRIMARY KEY, k i32, w i64)");
    s.execute(
      "INSERT INTO s SELECT g,g%4,CASE WHEN g%11<>0 THEN (g-256)::i64 END FROM generate_series(1,512) g",
    );
    s.execute("INSERT INTO d VALUES(1,1,5),(2,1,9),(3,1,NULL),(4,2,13),(5,3,17)");
    const want: bigint[] = [];
    for (let g = 257; g <= 512; g++) {
      if (g % 11 === 0) continue;
      const values = [[], [5, 9], [13], [17]][g % 4]!;
      for (const w of values) want.push(BigInt(g - 256 + w));
    }
    const from = "s LEFT JOIN d ON s.k=d.k AND d.id<>s.id";
    const body = "SELECT d.w AS z,s.k AS y,s.v AS x FROM " + from;
    const fold = (v: string, w: string, k: string, source: string) =>
      `SELECT ${k}%2,sum(host_twice(${v}+${w})) FILTER (WHERE ${v}>0),count(${w}) FILTER (WHERE ${k}<2),count(*) FROM ${source} GROUP BY ${k}%2`;
    for (const sql of [
      fold("s.v", "d.w", "s.k", from),
      fold("x", "z", "y", `(${body}) p`),
      ...["NOT MATERIALIZED", "MATERIALIZED"].map(
        (mode) => `WITH p AS ${mode} (${body}) ${fold("x", "z", "y", "p")}`,
      ),
    ]) {
      inputs.length = calls.length = 0;
      const rows = s.query(sql, []);
      assert.equal([...rows].length, 2, sql);
      rows.close();
      const path = rows.stats.paths.find((p) => p.path === "join/typed");
      assert.equal(path?.materializedRows, 0n, sql);
      assert.ok(largest(calls) > 1, sql);
      assert.deepEqual(inputs, want, sql);
    }

    // The second edge rejects the first target's own position. Both
    // matches at key 1 reach the callback, in order, except for NULLs.
    inputs.length = calls.length = want.length = 0;
    for (let g = 257; g <= 512; g += 4) {
      if (g % 11 === 0) continue;
      want.push(BigInt(g - 256 + 5 + 5 + 9), BigInt(g - 256 + 9 + 9 + 5));
    }
    const rows = s.query(
      `WITH p AS MATERIALIZED (
          SELECT e.w AS r, s.v AS x, d.w AS z FROM ${from} LEFT JOIN d e ON e.k=d.k AND e.id<>d.id
        ) SELECT sum(host_twice(x+z+z+r)) FILTER (WHERE x>0),count(*) FROM p`,
      [],
    );
    // 128 driver rows at key 1 produce three matches each except
    // s.id=1. Each then matches two e positions. Other keys emit once.
    const first = 128n * 3n - 1n + 384n;
    const second = 2n * (128n * 3n - 1n) + 384n;
    assert.deepEqual(
      [...rows].map((r) => r.map(show)),
      [[String(2n * want.reduce((a, v) => a + v)), String(second)]],
    );
    rows.close();
    const path = rows.stats.paths.find((p) => p.path === "join/typed");
    assert.equal(path?.calls, 2n);
    assert.equal(path?.rows, first + second);
    assert.equal(path?.materializedRows, 0n);
    assert.ok(largest(calls) > 1);
    assert.deepEqual(inputs, want);
  } finally {
    s.close();
    db.close();
  }
});

test("joined lane callbacks share nullable byte keys and repeated payload aliases", () => {
  const calls: number[] = [];
  const inputs: bigint[] = [];
  const b = withLaneTypes();
  const twice = twiceLane(calls, null);
  b.registerFunction({
    ...twice,
    laneKernel: (ctx, args, out, n) => {
      inputs.push(...(args[0] as BigInt64Array));
      twice.laneKernel!(ctx, args, out, n);
    },
  });
  const db = createMemoryDatabase({ environment: b.build() });
  const s = db.session({ maxCost: 1_000_000n, lifetimeMaxCost: 2_000_000n, capturePaths: true });
  try {
    s.execute("CREATE TABLE s(id i32 PRIMARY KEY, k i32, v i64, t text)");
    s.execute("CREATE TABLE d(k i32, w i64, l lvar, m bytea)");
    s.execute(
      "INSERT INTO s SELECT g,g%4,g,CASE WHEN g%4=1 THEN '' WHEN g%4=3 THEN '漢' END FROM generate_series(1,512) g",
    );
    s.execute("INSERT INTO d VALUES(1,1,'','\\x00ff'),(1,2,'é','\\x'),(3,3,'é',NULL)");
    const want: bigint[] = [];
    for (let i = 257; i < 512; i += 4) want.push(BigInt(i + 1), BigInt(i + 2), BigInt(i + 5));
    const body = "SELECT d.l AS a,s.t,d.m,d.l AS b,s.v,d.w FROM s LEFT JOIN d ON s.k=d.k";
    for (const mode of ["NOT MATERIALIZED", "MATERIALIZED"]) {
      inputs.length = calls.length = 0;
      const sql = `WITH p AS ${mode} (${body})
        SELECT t,a,m,count(b),count(*),sum(host_twice(v+w)) FILTER (WHERE v>256)
        FROM p GROUP BY t,a,m`;
      const rows = s.query(sql, []);
      assert.deepEqual(
        [...rows].map((r) => r.map(show)).sort(),
        [
          ["", "", "\\x00ff", "128", "128", "49152"],
          ["", "é", "\\x", "128", "128", "49280"],
          ["NULL", "NULL", "NULL", "0", "256", "NULL"],
          ["漢", "é", "NULL", "128", "128", "49664"],
        ].sort(),
      );
      rows.close();
      assert.equal(rows.stats.paths.find((p) => p.path === "join/typed")?.materializedRows, 0n);
      assert.equal(rows.stats.paths.find((p) => p.path === "group/typed")?.rows, 640n);
      assert.ok(largest(calls) > 1);
      assert.deepEqual(inputs, want);
    }
  } finally {
    s.close();
    db.close();
  }
});

test("joined lanes bind hidden byte keys and hand off custom equality before callbacks", () => {
  const calls: number[] = [];
  const b = withLaneTypes();
  b.registerType({
    name: "first_byte",
    componentId: "test/first-byte",
    input: (s: string) => UTF8.encode(s),
    output: (x: Uint8Array) => UTF8_DECODE.decode(x),
    key: (x: Uint8Array) => x.slice(0, 1),
  });
  b.registerFunction(twiceLane(calls, null));
  const db = createMemoryDatabase({ environment: b.build() });
  const s = db.session({ maxCost: 1_000_000n, lifetimeMaxCost: 2_000_000n, capturePaths: true });
  try {
    s.execute("CREATE TABLE s(k lvar, x first_byte, v i64)");
    s.execute("CREATE TABLE d(k lvar, x first_byte, w i64)");
    s.execute(
      "INSERT INTO s SELECT CASE WHEN g%2=0 THEN ''::lvar END, 'ab'::first_byte, g FROM generate_series(1,512) g",
    );
    s.execute("INSERT INTO d VALUES ('','ac',1),(NULL,'aa',2)");
    for (const key of ["k", "x"]) {
      calls.length = 0;
      const rows = s.query(`SELECT sum(host_twice(v+w)) FROM s JOIN d ON s.${key}=d.${key}`, []);
      assert.equal(show([...rows][0]![0]!), key === "k" ? "132096" : "528384");
      rows.close();
      assert.equal(
        rows.stats.paths.some((p) => p.path === "join/typed"),
        key === "k",
      );
      assert.equal(
        calls.reduce((n, k) => n + k, 0),
        key === "k" ? 256 : 1024,
      );
      if (key === "k") assert.ok(largest(calls) > 1);
    }
  } finally {
    s.close();
    db.close();
  }
});

test("joined lanes keep exact computed integers and hand off wide input before callbacks", () => {
  const calls: number[] = [];
  const b = Environment.builder();
  b.registerFunction(twiceLane(calls, null));
  const db = createMemoryDatabase({ environment: b.build() });
  const s = db.session({ maxCost: 1_000_000n, lifetimeMaxCost: 2_000_000n, capturePaths: true });
  try {
    s.execute("CREATE TABLE s(id i32 PRIMARY KEY,k i32,v i64)");
    s.execute("CREATE TABLE d(k i32,w i64)");
    s.execute("INSERT INTO s SELECT g,1,1 FROM generate_series(1,512) g");
    s.execute("INSERT INTO d VALUES (1,2)");
    let expected = 512n * 3n;
    for (const n of [9007199254740991n, 9007199254740993n]) {
      const compact = n <= BigInt(Number.MAX_SAFE_INTEGER);
      s.execute(`INSERT INTO s VALUES (${compact ? 513 : 514},1,${n})`);
      expected += n + 2n;
      calls.length = 0;
      const rows = s.query("SELECT sum(host_twice(s.v+d.w)) FROM s JOIN d ON s.k=d.k", []);
      assert.deepEqual(
        [...rows].map((r) => r.map(show)),
        [[String(2n * expected)]],
      );
      rows.close();
      assert.equal(
        rows.stats.paths.some((p) => p.path === "join/typed"),
        compact,
      );
      assert.equal(
        calls.reduce((a, b) => a + b, 0),
        compact ? 513 : 514,
      );
      if (compact) assert.ok(largest(calls) > 1);
    }
  } finally {
    s.close();
    db.close();
  }
});

// host_twice at the in-hand sites (the buffered projection, aggregate operands, the WHERE over rows
// in hand, the mutation sites) and the pulled ones (the streaming key scan's projection and WHERE,
// the streaming sort), each with a follow-up reading the table.
const laneSiteQueries: { sql: string; after: string }[] = [
  { sql: "SELECT id, host_twice(a), host_twice(id) FROM t WHERE id > 7", after: "" },
  { sql: "SELECT a, host_twice(a) FROM t ORDER BY a LIMIT 9 OFFSET 3", after: "" },
  { sql: "SELECT id, host_twice(a) FROM t ORDER BY id", after: "" },
  {
    sql: "SELECT id, host_twice(a) + 1 FROM t WHERE host_twice(a) > 100 ORDER BY id DESC",
    after: "",
  },
  { sql: "SELECT host_twice(a) FROM t ORDER BY id LIMIT 7 OFFSET 90", after: "" },
  { sql: "UPDATE t SET a = host_twice(a) WHERE id > 3", after: "SELECT * FROM t ORDER BY id" },
  {
    sql: "UPDATE t SET a = host_twice(a) + host_twice(id)",
    after: "SELECT * FROM t ORDER BY id",
  },
  {
    sql: "UPDATE t SET a = a + 1 WHERE id % 3 = 0 RETURNING id, host_twice(a), host_twice(old.a)",
    after: "SELECT * FROM t ORDER BY id",
  },
  {
    sql: "DELETE FROM t WHERE id < 150 RETURNING host_twice(a)",
    after: "SELECT * FROM t ORDER BY id",
  },
  {
    sql: "INSERT INTO t SELECT g + 1000, g FROM generate_series(1, 120) AS g RETURNING host_twice(a)",
    after: "SELECT count(*) FROM t",
  },
  {
    sql: "INSERT INTO t SELECT g, g FROM generate_series(150, 260) AS g ON CONFLICT (id) DO UPDATE SET a = 7 RETURNING host_twice(a)",
    after: "SELECT * FROM t ORDER BY id",
  },
  {
    sql:
      "MERGE INTO t USING (SELECT g AS id, g * 3 AS v FROM generate_series(1, 250) AS g) AS s ON t.id = s.id " +
      "WHEN MATCHED AND s.id % 7 <> 0 THEN UPDATE SET a = host_twice(s.v) WHEN NOT MATCHED THEN INSERT VALUES (s.id, s.v)",
    after: "SELECT * FROM t ORDER BY id",
  },
  {
    sql: "SELECT x.id FROM t AS x JOIN t AS y ON x.id = y.id WHERE host_twice(x.a) > 100",
    after: "",
  },
  { sql: "SELECT id, a + 1 FROM t WHERE host_twice(a) > 100", after: "" },
  { sql: "SELECT sum(host_twice(a)), max(host_twice(id)) FROM t", after: "" },
  { sql: "SELECT id % 4, sum(host_twice(a)) FROM t GROUP BY id % 4 ORDER BY 1", after: "" },
  {
    sql: "SELECT id % 2, id % 3, count(host_twice(a)) FROM t GROUP BY ROLLUP (id % 2, id % 3) ORDER BY 1, 2",
    after: "",
  },
];

test("a lane kernel matches the row kernel at every site", () => {
  for (const c of laneSiteQueries) {
    for (const materialized of [false, true]) {
      if (materialized && !c.sql.startsWith("SELECT")) continue;
      const calls: number[] = [];
      const lane = batchDb(twiceLane(calls, null), 200);
      const single = batchDb(twiceRow(null), 200);
      const sql = materialized ? `WITH c AS (${c.sql}) SELECT * FROM c` : c.sql;
      const l = siteRun(lane, sql, c.after);
      const r = siteRun(single, sql, c.after);
      assert.ok(!l.startsWith("error"), `${sql}: ${l.slice(0, 300)}`);
      assert.equal(l, r, sql);
      assert.ok(largest(calls) >= 2, `${sql}: largest lane call ${largest(calls)}`);
    }
  }
});

test("a HostLaneError raises at its row", () => {
  // The kernel fails at a = 57: the rows before it stand, and an earlier per-row error (division by
  // zero at id = 40) still wins, as with the single-row kernel.
  for (const sql of [
    "SELECT host_twice(a) FROM t",
    "SELECT 1 / (id - 40), host_twice(a) FROM t",
    "SELECT host_twice(a), 1 / (id - 40) FROM t",
    "SELECT host_twice(a), 1 / (id - 60) FROM t",
    "SELECT host_twice(a) FROM t ORDER BY id",
    "SELECT id FROM t WHERE host_twice(a) > 0 ORDER BY id",
    "SELECT host_twice(a), 1 / (id - 40) FROM t ORDER BY id",
    "SELECT host_twice(a), 1 / (id - 60) FROM t ORDER BY id",
    "UPDATE t SET a = host_twice(a) + 1 / (id - 60)",
    "SELECT sum(host_twice(a)) FROM t",
  ]) {
    const lane = batchDb(twiceLane([], 57n), 200);
    const single = batchDb(twiceRow(57n), 200);
    const after = "SELECT * FROM t ORDER BY id";
    const l = siteRun(lane, sql, after);
    const r = siteRun(single, sql, after);
    assert.ok(l.startsWith("error"), `${sql}: ${l.slice(0, 300)}`);
    assert.equal(l, r, sql);
  }
  // A failure past the rows the statement reaches is dropped, and a later chunk starts after it.
  const lane = batchDb(twiceLane([], 57n), 300);
  const single = batchDb(twiceRow(57n), 300);
  const sql = "SELECT id, host_twice(a) FROM t WHERE id <> 57";
  const l = batchRun(lane, sql);
  assert.ok(!l.startsWith("error"), l.slice(0, 300));
  assert.equal(l, batchRun(single, sql));
});

test("a plain throw from a lane kernel raises at the batch's first row", () => {
  // A plain error names no row: it is raised at the batch's first row, so here (the batch spans rows
  // 1…) it beats the division by zero at id = 40 that a HostLaneError at a = 57 would lose to.
  const plain: HostFunctionSpec = {
    name: "host_twice",
    argTypes: ["i64"],
    result: "i64",
    laneKernel: (_ctx, args, out) => {
      const a = args[0] as BigInt64Array;
      for (let i = 0; i < a.length; i++) {
        if (a[i] === 57n) throw new EngineError("invalid_parameter_value", "plain refusal");
        (out as BigInt64Array)[i] = a[i]! * 2n;
      }
    },
    volatility: "immutable",
  };
  for (const sql of [
    "SELECT host_twice(a), 1 / (id - 40) FROM t",
    "SELECT host_twice(a), 1 / (id - 40) FROM t ORDER BY id",
  ]) {
    assert.equal(batchRun(batchDb(plain, 200), sql), "error 22023 22023: plain refusal", sql);
    const named = batchRun(batchDb(twiceLane([], 57n), 200), sql);
    assert.ok(named.startsWith("error 22012"), `${sql}: ${named}`);
  }
  // A lone call (no prefetch) raises the plain error as it is.
  const e = errOf(() => queryOutcome(batchDb(plain, 5), "SELECT host_twice(57)"));
  assert.equal(e?.code, "22023");
});

test("a lane kernel's out-of-range row is 22000", () => {
  for (const row of [(n: number) => n, (_n: number) => -1]) {
    const bad: HostFunctionSpec = {
      name: "host_bad",
      argTypes: ["i64"],
      result: "i64",
      laneKernel: (_ctx, args) => {
        const n = (args[0] as BigInt64Array).length;
        throw new HostLaneError(row(n), new EngineError("invalid_parameter_value", "never raised"));
      },
      volatility: "immutable",
    };
    for (const sql of [
      "SELECT host_bad(a) FROM t",
      "SELECT host_bad(a) FROM t ORDER BY id",
      "SELECT host_bad(3)",
    ]) {
      const e = errOf(() => queryOutcome(batchDb(bad, 20), sql));
      assert.equal(e?.code, "22000", sql);
      assert.match(
        e!.message,
        /^22000: host function host_bad reported a failure at row -?\d+ of a batch of \d+ rows$/,
      );
    }
  }
  // The exact text, through a lone call (a one-row batch).
  const past: HostFunctionSpec = {
    name: "host_bad",
    argTypes: ["i64"],
    result: "i64",
    laneKernel: () => {
      throw new HostLaneError(1, new EngineError("invalid_parameter_value", "never raised"));
    },
    volatility: "immutable",
  };
  assert.equal(
    errOf(() => queryOutcome(batchDb(past, 5), "SELECT host_bad(3)"))?.message,
    "22000: host function host_bad reported a failure at row 1 of a batch of 1 rows",
  );
  // A kernel that shortens its varbytes output lane is caught, not read past.
  const short: HostFunctionSpec = {
    name: "host_short",
    argTypes: ["i64"],
    result: "text",
    laneKernel: (_ctx, _args, out) => {
      (out as Uint8Array[]).length = 0;
    },
    volatility: "immutable",
  };
  const se = errOf(() => queryOutcome(batchDb(short, 5), "SELECT host_short(a) FROM t"));
  assert.equal(se?.code, "22000");
  assert.equal(
    se?.message,
    "22000: host function host_short replaced its output lane with a shorter one",
  );
  // A HostLaneError with no cause names nothing to raise either.
  const empty: HostFunctionSpec = {
    name: "host_empty",
    argTypes: ["i64"],
    result: "i64",
    laneKernel: () => {
      throw new HostLaneError(0, undefined);
    },
    volatility: "immutable",
  };
  assert.equal(
    errOf(() => queryOutcome(batchDb(empty, 5), "SELECT host_empty(a) FROM t"))?.code,
    "22000",
  );
});

test("lane kernel registration refuses types without a lane", () => {
  const noop: HostLaneKernel = () => {};
  for (const c of [
    { args: ["interval"], result: "i64", bad: "interval" },
    { args: ["i64", "numeric"], result: "i64", bad: "decimal" },
    { args: ["i64"], result: "jsonb", bad: "jsonb" },
    { args: ["text"], result: "interval", bad: "interval" },
  ]) {
    const e = errOf(() =>
      Environment.builder().registerFunction({
        name: "f",
        argTypes: c.args,
        result: c.result,
        laneKernel: noop,
      }),
    );
    assert.equal(e?.code, "22023", JSON.stringify(c));
    assert.equal(e?.message, `22023: host function f: a lane kernel cannot take type ${c.bad}`);
  }
  // An unknown type name is still 42704, before the lane check.
  const e = errOf(() =>
    Environment.builder().registerFunction({
      name: "f",
      argTypes: ["nope"],
      result: "i64",
      laneKernel: noop,
    }),
  );
  assert.equal(e?.code, "42704");
  // Exactly one kernel shape.
  for (const spec of [
    { kernel: () => intValue(1n), laneKernel: noop },
    { batchKernel: () => {}, laneKernel: noop },
    {},
  ]) {
    const e2 = errOf(() =>
      Environment.builder().registerFunction({ name: "f", argTypes: [], result: "i64", ...spec }),
    );
    assert.equal(e2?.code, "22023");
    assert.equal(
      e2?.message,
      "22023: host function f: exactly one of kernel, batchKernel, laneKernel, setKernel, windowKernel or engineKernel must be given",
    );
  }
});

const UTF8 = new TextEncoder();
const UTF8_DECODE = new TextDecoder();

function hexIn(text: string): Uint8Array {
  if (!/^([0-9a-f]{2})*$/.test(text)) throw new Error("bad hex");
  const out = new Uint8Array(text.length / 2);
  for (let i = 0; i < out.length; i++) out[i] = Number.parseInt(text.slice(2 * i, 2 * i + 2), 16);
  return out;
}

function hexOut(body: Uint8Array): string {
  let s = "";
  for (const b of body) s += b.toString(16).padStart(2, "0");
  return s;
}

// laneTypes are host types of every class a host may claim, for the round trip.
function laneTypes(): HostTypeSpec[] {
  return [
    {
      name: "lint",
      componentId: "test/lint",
      class: "int32",
      input: (text: string) => BigInt(text),
      output: (v: bigint) => String(v),
    },
    { name: "lfix", componentId: "test/lfix", class: "bytes(4)", input: hexIn, output: hexOut },
    {
      name: "lvar",
      componentId: "test/lvar",
      input: (text: string) => UTF8.encode(text),
      output: (body: Uint8Array) => UTF8_DECODE.decode(body),
    },
  ];
}

function withLaneTypes(): EnvironmentBuilder {
  const b = Environment.builder();
  for (const t of laneTypes()) b.registerType(t);
  return b;
}

test("packed fold inputs are compacted together and independent of storage and other lanes", (t) => {
  const gather = t.mock.method(HostLaneScratch.prototype, "packed");
  const b = withLaneTypes();
  const replacement = new Uint8Array(1024).fill(17);
  for (const strict of [true, false]) {
    const spec: HostFunctionSpec = {
      name: strict ? "probe_strict" : "probe_nullable",
      argTypes: ["i32", "i64", "lint", "lfix", "lvar", "lvar", "text", "boolean"],
      result: "i32",
      volatility: "immutable",
      strict,
      cost: 3n,
      laneKernel: (_ctx, args, out, masks) => {
        const id = args[0] as Int32Array;
        const wide = args[1] as BigInt64Array;
        const fixed = args[3] as FixedLane;
        const variable = args[4] as VarLane;
        const same = args[5] as VarLane;
        const param = args[6] as VarLane;
        for (let i = 0; i < id.length; i++) {
          const missing = id[i]! % 3 === 0;
          assert.equal(Boolean(masks[1]?.[i]), missing);
          assert.equal(wide[i], missing ? 0n : 9223372036854775807n);
          assert.equal((args[2] as Int32Array)[i], -19);
          assert.equal(fixed.bytes[i * 4], 0xde);
          assert.equal(variable.ends[i], i + 1);
          assert.equal(variable.blob[i], 65);
          assert.equal(param.blob[i], 66);
          assert.equal((args[7] as Uint8Array)[i], id[i]! % 2);
        }
        // Even a misbehaving kernel cannot write into a stored body or
        // repeated parameter, nor redirect the next gather's writes.
        fixed.bytes.fill(0);
        variable.blob.fill(0);
        variable.ends.fill(0);
        param.blob.fill(0);
        masks[1]?.fill(0);
        wide.fill(-1n);
        assert.ok(same.blob.every((x) => x === 65));
        fixed.bytes = replacement;
        variable.blob = replacement;
        args[7] = replacement;
        (out as Int32Array).fill(1);
      },
    };
    b.registerFunction(spec);
    b.registerFunction({ ...spec, name: `${spec.name}_sized`, sizeCost: 5n });
  }
  const db = createMemoryDatabase({ environment: b.build(), pageSize: 1024 });
  const s = db.session({ maxCost: 1_000_000n, lifetimeMaxCost: 10_000_000n });
  s.execute("CREATE TABLE t(id i32 PRIMARY KEY,w i64,k lint,f lfix,v lvar,b boolean)");
  s.execute(
    "INSERT INTO t SELECT g,CASE WHEN g%3=0 THEN NULL ELSE 9223372036854775807 END,'-19'::lint,'deadbeef'::lfix,'A'::lvar,g%2=1 FROM generate_series(1,600) g",
  );
  const param = textValue("B");
  for (const [fn, count] of [
    ["probe_strict", 400],
    ["probe_nullable", 600],
  ] as const) {
    const cost = (name: string) => {
      gather.mock.resetCalls();
      const out = queryOutcome(s, `SELECT sum(${name}(id,w,k,f,v,v,$1,b)) FROM t`, [param]);
      assert.equal(out.kind, "query");
      assert.equal(show(out.rows[0]![0]!), String(count));
      assert.ok(
        gather.mock.calls.some((c) => (c.result ?? 0) > 1),
        name,
      );
      assert.ok(replacement.every((x) => x === 17));
      return out.cost;
    };
    assert.equal(cost(`${fn}_sized`) - cost(fn), 5n * 3n * BigInt(count));
  }
  // Interleave two signatures with different compact positions and
  // different size charges. Each later kernel repeats the checks above.
  gather.mock.resetCalls();
  const copy = t.mock.method(HostLaneScratch.prototype, "copyPacked");
  const args = "(id,w,k,f,v,v,$1,b)";
  const sums = ["strict", "nullable", "strict_sized", "nullable_sized"].map(
    (name) => `sum(probe_${name}${args})`,
  );
  const r = queryOutcome(s, `SELECT ${sums.join(",")} FROM t`, [param]);
  assert.equal(r.kind, "query");
  assert.deepEqual(r.rows[0]!.map(show), ["400", "600", "400", "600"]);
  assert.ok(copy.mock.calls.length > 1);
  assert.equal(copy.mock.calls.length, gather.mock.calls.filter((c) => c.result).length);
  assert.ok(replacement.every((x) => x === 17));
  assert.equal(show(oneVal(s, "SELECT count(*) FROM t WHERE v='A' AND f='deadbeef'")), "600");
  s.close();
  db.close();
});

test("nonadjacent grouped consumers gather each argument tuple once and invoke every kernel", (t) => {
  const gather = t.mock.method(HostLaneScratch.prototype, "packed");
  const copy = t.mock.method(HostLaneScratch.prototype, "copyPacked");
  const b = Environment.builder();
  let calls = 0;
  for (const name of ["probe_mul", "probe_other"]) {
    b.registerFunction({
      name,
      argTypes: ["i64", "i32"],
      result: "i64",
      cost: name === "probe_mul" ? 2n : 3n,
      volatility: "immutable",
      laneKernel: (_ctx, args, out) => {
        const x = args[0] as BigInt64Array,
          y = args[1] as Int32Array;
        calls++;
        for (let i = 0; i < x.length; i++) (out as BigInt64Array)[i] = x[i]! * BigInt(y[i]!);
        x.fill(0n);
        y.fill(-1);
      },
    });
  }
  const db = createMemoryDatabase({ environment: b.build() });
  const s = db.session({ maxCost: 100_000n, lifetimeMaxCost: 1_000_000n, capturePaths: true });
  try {
    s.execute("CREATE TABLE t(id i32 PRIMARY KEY,k i32,v i64,w i32)");
    // Strided keys share their low 16 bits. 0 and 65537 collide in
    // the lookup cache and must still reach different accumulators.
    s.execute(
      "INSERT INTO t SELECT g,CASE WHEN g%17=0 THEN 65537 ELSE (g%5-2)*65536 END,CASE WHEN g%7<>0 THEN g END,CASE WHEN g%11<>0 THEN g%13 END FROM generate_series(1,513) g",
    );
    const tail = " FROM t WHERE k<100000 GROUP BY k ORDER BY k";
    const expected = rowsOf(s, "SELECT k,count(v*w),min(v*k),sum(v*w+k),max(v*k),min(v*w)" + tail);
    const rows = s.query(
      "SELECT k,count(probe_mul(v,w)),min(probe_mul(v,k)),sum(probe_other(v,w)+k),max(probe_other(v,k)),min(probe_mul(v,w))" +
        tail,
      [],
    );
    assert.deepEqual([...rows], expected);
    rows.close();
    const typed = rows.stats.paths.find((p) => p.path === "group/typed");
    assert.equal(typed?.rows, 513n);
    assert.equal(typed.materializedRows, 0n);
    // The predicate, group lookup and +k share a single key window.
    assert.equal(rows.stats.paths.find((p) => p.path === "decode/integer")?.rows, 513n);
    const active = gather.mock.calls.filter((c) => c.result).length;
    assert.ok(active > 2);
    assert.equal(copy.mock.calls.length, (3 * active) / 2);
    assert.equal(calls, (5 * active) / 2);
  } finally {
    s.close();
    db.close();
  }
});

test("a fold settles multiple rows at once and flushes through a failing callback", (t) => {
  const b = Environment.builder();
  b.registerFunction(twiceLane([], 300n));
  const db = createMemoryDatabase({ environment: b.build() });
  const s = db.session({ maxCost: 100_000n, lifetimeMaxCost: 1_000_000n });
  s.execute("CREATE TABLE t(id i64 PRIMARY KEY, k i32)");
  s.execute("INSERT INTO t SELECT g, g%2 FROM generate_series(1,513) g");
  const debits: number[] = [];
  const flush = FoldCharges.prototype.flush;
  t.mock.method(FoldCharges.prototype, "flush", function (this: FoldCharges, meter: Meter) {
    if (this.pending) debits.push(this.pending);
    flush.call(this, meter);
  });
  // Filter each input. Only survivors pay for host_twice and addition.
  const count = (k: number) => oneVal(s, `SELECT count(host_twice(id)+1) FROM t WHERE k=${k}`);
  assert.equal(show(count(1)), "257");
  assert.ok(largest(debits) > 7);
  assert.equal(
    debits.reduce((a, b) => a + b),
    513 + 257 * 6,
  );
  debits.length = 0;
  assert.equal(errOf(() => count(0))?.code, "22023");
  assert.equal(
    debits.reduce((a, b) => a + b),
    300 + 150 * 6,
  );
  s.execute("CREATE TABLE gaps(id i32 PRIMARY KEY, v i64)");
  s.execute("INSERT INTO gaps VALUES (1,1),(2,NULL),(3,3),(4,4)");
  debits.length = 0;
  assert.equal(show(oneVal(s, "SELECT count(host_twice(v)+1) FROM gaps")), "3");
  // A strict NULL still owes the call and addition. It need not split a
  // fully gathered window into two runs.
  assert.deepEqual(debits, [24]);
  s.close();
  db.close();
});

test("whole folds consume compact answers without visiting individual results", (t) => {
  const take = t.mock.method(HostBatch.prototype, "takeFold");
  const calls: number[] = [];
  const b = Environment.builder();
  b.registerFunction(twiceLane(calls, 300n, new EngineError("cost_limit_exceeded", "stop")));
  const before: number[] = [],
    after: number[] = [];
  b.registerFunction({ ...twiceLane(before, null), name: "before_failure" });
  b.registerFunction({ ...twiceLane(after, null), name: "after_failure" });
  const db = createMemoryDatabase({ environment: b.build() });
  const s = db.session({ maxCost: 100_000n, lifetimeMaxCost: 1_000_000n, capturePaths: true });
  s.execute("CREATE TABLE t(id i64 PRIMARY KEY, k i32, v i64)");
  s.execute("INSERT INTO t SELECT g,g%2,CASE WHEN g%3<>0 THEN g END FROM generate_series(1,513) g");
  const rows = s.query(
    "SELECT count(host_twice(v)),sum(host_twice(id)),min(host_twice(v)),max(host_twice(v)) FROM t WHERE k=1",
    [],
  );
  assert.deepEqual([...rows][0]!.map(show), ["171", "132098", "2", "1022"]);
  rows.close();
  const typed = rows.stats.paths.find((p) => p.path === "aggregate/typed");
  assert.equal(typed?.rows, 513n);
  assert.equal(typed?.materializedRows, 0n);
  assert.ok(!rows.stats.paths.some((p) => p.path === "aggregate/column"));
  assert.equal(take.mock.calls.length, 0);
  assert.ok(largest(calls) > 1 && largest(calls) <= 256);
  assert.equal(
    calls.reduce((a, b) => a + b),
    171 * 3 + 257,
  );
  // A terminal failure prevents the enclosing SQL attempt from retrying.
  // Consume the failed lane's prefix without repeating host work.
  calls.length = 0;
  assert.equal(errOf(() => oneVal(s, "SELECT sum(host_twice(id)) FROM t"))?.code, "54P01");
  assert.ok(take.mock.calls.length > 0);
  assert.ok(calls.reduce((a, b) => a + b) <= 512);
  // The middle call fails after forwarding pristine inputs. The prefix
  // consumer keeps all earlier answers and the later call gets its
  // whole window, independent of the failing call's shortened prefix.
  calls.length = 0;
  const failed = "SELECT sum(before_failure(id)+host_twice(id)+after_failure(id)) FROM t";
  assert.equal(errOf(() => oneVal(s, failed))?.code, "54P01");
  assert.deepEqual(before, calls);
  assert.deepEqual(after, calls);
  assert.ok(calls.reduce((a, b) => a + b) <= 512);
  // The first window fits the conservative SUM bound. The rest
  // completes with ordinary checks, with no overlap in attribution.
  s.setMaxCost(4000n);
  const mixed = s.query("SELECT sum(host_twice(v)) FROM t WHERE k=1", []);
  assert.equal([...mixed].length, 1);
  mixed.close();
  const window = mixed.stats.paths.find((p) => p.path === "aggregate/typed")!;
  const suffix = mixed.stats.paths.find((p) => p.path === "aggregate/column")!;
  assert.ok(window.rows > 0n && suffix.rows > 0n);
  assert.equal(window.rows + suffix.rows, 513n);
  s.close();
  db.close();
});

test("overlapping float arguments share a decode without sharing compact positions", (t) => {
  const loads = t.mock.method(PackedInput.prototype, "load");
  const gathers = t.mock.method(HostLaneScratch.prototype, "packed");
  const b = Environment.builder();
  let submitted = 0;
  b.registerFunction({
    name: "test_ratio",
    argTypes: ["f32", "f64"],
    result: "f64",
    volatility: "immutable",
    cost: 3n,
    laneKernel: (_ctx, args, out) => {
      const x = args[0] as Float32Array,
        y = args[1] as Float64Array;
      submitted += x.length;
      for (let i = 0; i < x.length; i++) (out as Float64Array)[i] = x[i]! / y[i]!;
      x.fill(-999);
      y.fill(0);
    },
  });
  const db = createMemoryDatabase({ environment: b.build() });
  const s = db.session({ maxCost: 100_000n, lifetimeMaxCost: 1_000_000n, capturePaths: true });
  try {
    s.execute("CREATE TABLE t(id i32 PRIMARY KEY,k i32,x f32,y f64,z f64)");
    // Equal total cardinality, disjoint NULL positions in the two denominators.
    s.execute(
      "INSERT INTO t SELECT g,(g/2)%4,CASE WHEN g%16>=2 THEN g::f32 END,CASE WHEN g%2=0 THEN 1::f64 END,CASE WHEN g%2=1 THEN 2::f64 END FROM generate_series(0,1023) g",
    );
    const sql = (a: string, b: string) =>
      `SELECT k,count(${a}),count(${b}),sum(${a}),sum(${b}) FROM t WHERE k<3 GROUP BY k ORDER BY k`;
    const expected = rowsOf(s, sql("x::f64/y", "x::f64/z"));
    const q = s.query(sql("test_ratio(x,y)", "test_ratio(x,z)"), []);
    assert.deepEqual([...q], expected);
    q.close();
    assert.equal(q.stats.paths.find((p) => p.path === "group/typed")?.rows, 1024n);
    assert.equal(submitted, 640);
    assert.ok(loads.mock.calls.length > 1);
    assert.equal(gathers.mock.calls.length, 2 * loads.mock.calls.length);
  } finally {
    s.close();
    db.close();
  }
});

test("overlapping i64 arguments share safe windows and decline wide slots without a stale prefix", (t) => {
  const loads = t.mock.method(PackedInput.prototype, "load");
  const gathers = t.mock.method(HostLaneScratch.prototype, "packed");
  const b = Environment.builder();
  b.registerFunction({
    name: "test_mod",
    argTypes: ["i64", "i32"],
    result: "i32",
    volatility: "immutable",
    cost: 3n,
    laneKernel: (_ctx, args, out) => {
      const v = args[0] as BigInt64Array,
        w = args[1] as Int32Array;
      for (let i = 0; i < v.length; i++) (out as Int32Array)[i] = Number(v[i]! % 97n) + w[i]!;
      v.fill(-1n);
    },
  });
  const db = createMemoryDatabase({ environment: b.build() });
  const s = db.session({ maxCost: 100_000n, lifetimeMaxCost: 1_000_000n });
  try {
    s.execute("CREATE TABLE t(id i32 PRIMARY KEY,v i64,w i32,k i32)");
    const check = () =>
      assert.deepEqual(
        rowsOf(s, "SELECT sum(test_mod(v,w)),sum(test_mod(v,k)) FROM t WHERE k<47"),
        rowsOf(s, "SELECT sum((v%97)::i32+w),sum((v%97)::i32+k) FROM t WHERE k<47"),
      );
    s.execute(
      "INSERT INTO t SELECT g,CASE WHEN g%7<>0 THEN (g-512)::i64 END,CASE WHEN g%11<>0 THEN g%13 END,g%64 FROM generate_series(1,1024) g",
    );
    check();
    assert.ok(loads.mock.calls.length > 1);
    assert.equal(gathers.mock.calls.length, 2 * loads.mock.calls.length);
    const [pass, leaf, start] = loads.mock.calls[0]!.arguments;
    const input = new PackedInput("v", 1, "int64", 4);
    assert.ok(input.load(pass, leaf, start, 2));
    assert.ok(input.ready(pass, 2));
    assert.ok(!input.ready(pass, 3));
    const declined = { ...leaf, bindNumSlot: () => (i: number) => (i === start + 2 ? NaN : 0) };
    assert.ok(!input.load(pass, declined, start, 3));
    assert.ok(!input.ready(pass, 2));
    assert.equal(input.count, 0);
    s.execute("UPDATE t SET v=9007199254740992::i64+id");
    check();
  } finally {
    s.close();
    db.close();
  }
});

test("identical immutable float lanes share only successful private results", (t) => {
  const b = Environment.builder();
  const copy = t.mock.method(HostLaneScratch.prototype, "copyPacked");
  const calls = new Map<string, number>();
  let exposed: Float32Array | undefined;
  let charged = 0,
    failed = 0;
  b.registerFunction({
    name: "float_charge",
    argTypes: ["f32"],
    result: "f64",
    cost: 3n,
    volatility: "immutable",
    laneKernel: (ctx, args, out) => {
      ctx.charge(1n);
      const x = args[0] as Float32Array;
      charged += x.length;
      (out as Float64Array).set(x);
    },
  });
  b.registerFunction({
    name: "float_fail",
    argTypes: ["f32"],
    result: "f64",
    cost: 3n,
    volatility: "immutable",
    laneKernel: () => {
      failed++;
      throw new HostLaneError(1, new EngineError("cost_limit_exceeded", "stop"));
    },
  });
  for (const name of ["float_once", "float_stable", "float_other"]) {
    b.registerFunction({
      name,
      argTypes: ["f32"],
      result: "f32",
      cost: 3n,
      volatility: name === "float_stable" ? "stable" : "immutable",
      laneKernel: (_ctx, args, out) => {
        const x = args[0] as Float32Array,
          dst = out as Float32Array;
        calls.set(name, (calls.get(name) ?? 0) + x.length);
        if (name === "float_once") exposed = dst;
        // Even an intervening kernel misusing a previous writable
        // output cannot change the value pending for another consumer.
        if (name === "float_other") exposed?.fill(-999);
        for (let i = 0; i < x.length; i++) dst[i] = x[i]! + (name === "float_other" ? 1 : 0);
        x.fill(-99);
      },
    });
  }
  const db = createMemoryDatabase({ environment: b.build() });
  const s = db.session({ maxCost: 100_000n, lifetimeMaxCost: 1_000_000n, capturePaths: true });
  try {
    s.execute("CREATE TABLE t(id i32 PRIMARY KEY, k i32, x f32)");
    s.execute(
      "INSERT INTO t SELECT g,g%4,CASE WHEN g%5<>0 THEN g::f32 END FROM generate_series(1,513) g",
    );
    for (const group of ["", " GROUP BY k ORDER BY k"]) {
      const run = (name: string) => {
        calls.clear();
        copy.mock.resetCalls();
        exposed = undefined;
        const x = name + "(x)";
        const q = s.query(
          `SELECT sum(${x}),min(float_other(x)),avg(${x}),count(${x}),max(${x}) FROM t WHERE k<3${group}`,
          [],
        );
        const values = [...q];
        q.close();
        assert.ok(q.stats.paths.some((p) => p.path.endsWith("/typed") && p.rows === 513n));
        assert.equal(calls.get("float_other"), 308);
        return { values, cost: q.cost };
      };
      const expected = run("float_stable");
      assert.equal(calls.get("float_stable"), 4 * 308);
      const copies = copy.mock.calls.length;
      assert.deepEqual(run("float_once"), expected);
      assert.equal(calls.get("float_once"), 308);
      assert.equal(copy.mock.calls.length * 4, copies);
    }
    // Context use abandons speculation. Each occurrence must perform
    // its own charged work. Failed prefixes likewise remain independent.
    oneVal(s, "SELECT sum(float_charge(x)) + avg(float_charge(x)) FROM t WHERE k<3");
    assert.equal(charged, 2 * 308);
    const failedSql = "SELECT sum(float_fail(x)) + avg(float_fail(x)) FROM t";
    assert.equal(errOf(() => oneVal(s, failedSql))?.code, "54P01");
    assert.equal(failed, 2);
  } finally {
    s.close();
    db.close();
  }
});

test("floating folds consume ordered compact lanes without boxing extrema or composed operands", (t) => {
  const take = t.mock.method(HostBatch.prototype, "takeFold");
  const builder = Environment.builder();
  let evaluations = 0;
  builder.registerFunction({
    name: "host_ratio",
    argTypes: ["f32", "f64"],
    result: "f64",
    volatility: "immutable",
    cost: 5n,
    laneKernel: (_ctx, args, out) => {
      const x = args[0] as Float32Array,
        y = args[1] as Float64Array;
      evaluations += x.length;
      for (let i = 0; i < x.length; i++) (out as Float64Array)[i] = x[i]! / y[i]!;
    },
  });
  const db = createMemoryDatabase({ environment: builder.build() });
  const s = db.session({ maxCost: 100_000n, lifetimeMaxCost: 1_000_000n, capturePaths: true });
  try {
    s.execute("CREATE TABLE t(id i64 PRIMARY KEY, k i32, x f32, y f64)");
    s.execute(
      "INSERT INTO t SELECT g,g%5,CASE WHEN g%7<>0 THEN g::f32 END,CASE WHEN g%3<>0 THEN (g%11+1)::f64 END FROM generate_series(1,513) g",
    );
    s.execute("INSERT INTO t VALUES(514,1,'NaN',1),(515,2,'-0',1),(516,3,'Infinity',1)");
    for (const sql of [
      "SELECT count(f) FROM t",
      "SELECT sum(f) FROM t",
      "SELECT count(f),sum(f),avg(f),min(f),max(f) FROM t WHERE k<3",
      "SELECT sum((f)*y+x::f64) FROM t WHERE k=4",
      "SELECT k,sum(f),avg(f),min(f),max(f) FROM t GROUP BY k ORDER BY k",
    ]) {
      const run = (operand: string) => {
        const rows = s.query(sql.replace(/\bf\b/g, operand), []);
        const values = [...rows];
        rows.close();
        return { values, paths: rows.stats.paths };
      };
      const expected = run("x::f64/y");
      evaluations = 0;
      const result = run("host_ratio(x,y)");
      if (sql.includes("GROUP BY")) {
        // 513 - 73 multiples of seven - 171 multiples of three
        // + 24 multiples of both + 3 explicit special values.
        assert.equal(evaluations, 296);
      }
      assert.deepEqual(result.values, expected.values, sql);
      for (const { paths } of [expected, result]) {
        const path = paths.find((p) => /^(aggregate|group)\/(typed|packed)$/.test(p.path));
        assert.equal(path?.rows, 516n, sql);
        assert.equal(path.materializedRows, 0n, sql);
      }
      assert.equal(take.mock.calls.length, 0, sql);
    }
    // A checked SQL sibling and an unfiltered COUNT(*) share the
    // filtered callback's lookup even when their input sets differ.
    const mixed = (operand: string) =>
      `SELECT k,sum(x::f64/y),count(*),sum(${operand}) FILTER (WHERE id%3<>0) FROM t WHERE k<3 GROUP BY k ORDER BY k`;
    evaluations = 0;
    const withLane = s.query(mixed("host_ratio(x,y)"), []);
    const got = [...withLane];
    withLane.close();
    assert.deepEqual(got, rowsOf(s, mixed("x::f64/y")));
    const selected = (g: number) => g % 5 < 3 && g % 3 !== 0 && g % 7 !== 0;
    // The last three explicit inputs have keys 1, 2 and 3.
    const picked = Array.from({ length: 513 }, (_, i) => i + 1).filter(selected);
    assert.equal(evaluations, picked.length + 2);
    assert.equal(withLane.stats.paths.find((p) => p.path === "group/typed")?.rows, 516n);
    // COUNT checks the entire eager tree even when a strict call has
    // no result to submit on the left.
    s.execute("CREATE TABLE trap(id i64 PRIMARY KEY, x f32, y f64)");
    s.execute("INSERT INTO trap VALUES(1,NULL,1)");
    for (const lhs of ["host_ratio(x,y)", "x::f64/y"]) {
      const sql = `SELECT count(${lhs}+y/(y-y)) FROM trap`;
      assert.equal(errOf(() => oneVal(s, sql))?.code, "22012");
    }
    // Revisit ordinals 0 and 256 in alternating positions. They must
    // flush each other's scratch slot without changing either history.
    s.execute("UPDATE t SET k=CASE WHEN id<=257 THEN id-1 ELSE (id%2)*256 END");
    const stats = (x: string) =>
      `SELECT k,count(${x}),sum(${x}),avg(${x}),min(${x}),max(${x}) FROM t GROUP BY k ORDER BY k`;
    evaluations = 0;
    const collision = s.query(stats("host_ratio(x,y)"), []);
    const actual = [...collision];
    collision.close();
    assert.equal(collision.stats.paths.find((p) => p.path === "group/typed")?.rows, 516n);
    assert.deepEqual(actual, rowsOf(s, stats("x::f64/y")));
    assert.equal(evaluations, 296);
  } finally {
    s.close();
    db.close();
  }
});

test("ordered reductions keep compact positions across groups and spill handover", (t) => {
  const calls: number[] = [];
  const builder = Environment.builder();
  builder.registerFunction(twiceLane(calls, null));
  builder.registerFunction({
    name: "float_id",
    argTypes: ["f64"],
    result: "f64",
    cost: 2n,
    volatility: "immutable",
    laneKernel: (_ctx, args, out) => {
      const values = args[0] as Float64Array;
      calls.push(values.length);
      (out as Float64Array).set(values);
    },
  });
  const dir = mkdtempSync(join(tmpdir(), "jed-lane-groups-"));
  const db = createDatabase(join(dir, "test.jed"), {
    environment: builder.build(),
    skipFsync: true,
    locking: "none",
  });
  const s = db.session({
    maxCost: 100_000n,
    lifetimeMaxCost: 1_000_000n,
    maxQueryMemoryBytes: 1_048_576n,
    capturePlan: true,
    capturePaths: true,
  });
  try {
    s.execute("CREATE TABLE t(id i64 PRIMARY KEY, k i64, v i64, keep bool)");
    s.execute(
      "INSERT INTO t SELECT g, CASE WHEN g%3<>0 THEN 9007199254740992::i64+g%2 END, CASE WHEN g%5<>0 THEN g END, g%4<>0 FROM generate_series(1,513) g",
    );
    const take = t.mock.method(HostBatch.prototype, "takeFold");
    const sql =
      "SELECT k,count(host_twice(id)),sum(host_twice(v)-host_twice(id)+v) FROM t WHERE keep GROUP BY k ORDER BY k";
    const observe = (query = sql) => {
      calls.length = 0;
      take.mock.resetCalls();
      const rows = s.query(query, []);
      const values = [...rows].map((row) => row.map(show));
      rows.close();
      const typed = rows.stats.paths.find((p) => p.path === "group/typed");
      const suffix = rows.stats.paths.find((p) => p.path === "group/column");
      assert.equal(typed?.materializedRows, 0n);
      assert.equal(typed!.rows + (suffix?.rows ?? 0n), 513n);
      // Every kept row invokes two calls on id. A strict NULL removes
      // only the call on v, including after the table hands over.
      assert.equal(
        calls.reduce((a, b) => a + b),
        3 * 385 - 77,
      );
      return { values, cost: rows.cost, plan: rows.stats.plan };
    };
    const resident = observe();
    assert.deepEqual(
      resident.values.map((r) => r[0]),
      ["9007199254740992", "9007199254740993", "NULL"],
    );
    assert.equal(take.mock.calls.length, 0);
    // Both ceilings admit the first window. At the tighter lifetime
    // balance a suffix must continue in the ordinary record visitor.
    s.setLifetimeMaxCost(s.lifetimeCost() + 11_000n);
    assert.deepEqual(observe(), resident);
    assert.ok(take.mock.calls.length > 0);
    s.setLifetimeMaxCost(1_000_000n);
    // Both key components can be NULL. The tuple probe must agree
    // with the spill reader on neighboring exact keys above 2^53.
    const tuple = sql
      .replace("SELECT k,", "SELECT k,v,")
      .replace("GROUP BY k ORDER BY k", "GROUP BY k,v ORDER BY k,v");
    const pairs = observe(tuple);
    // All 20 rows fit one packed window. The first result skips the
    // entire k=0 group. The second has different holes. Neither may
    // be evaluated again when the first admitted row triggers spill.
    s.execute("CREATE TABLE f(id i32 PRIMARY KEY,k i32,x f64,y f64,keep bool)");
    s.execute(
      "INSERT INTO f SELECT g,g%3,CASE WHEN g%3<>0 THEN g::f64 END,CASE WHEN g%5<>0 THEN g::f64 END,g%4<>0 FROM generate_series(1,20) g",
    );
    const observeFloats = (typedRows: bigint) => {
      calls.length = 0;
      const rows = s.query(
        "SELECT k,count(float_id(x)),max(float_id(y)),sum(float_id(x)),avg(float_id(x)),min(float_id(y)) FROM f WHERE keep GROUP BY k ORDER BY k",
        [],
      );
      const values = [...rows];
      rows.close();
      assert.deepEqual(calls, [10, 12]);
      assert.equal(rows.stats.paths.find((p) => p.path === "group/typed")?.rows, typedRows);
      assert.equal(values[0]![1]!.kind, "int");
      assert.equal(show(values[0]![1]!), "0");
      return { values, cost: rows.cost };
    };
    const floating = observeFloats(20n);
    // The same immutable call receives two disjoint sets of five
    // arguments. Group zero must survive even though both skip it.
    const observeFiltered = (typedRows: bigint) => {
      calls.length = 0;
      const rows = s.query(
        "SELECT k,count(*),sum(float_id(x)) FILTER (WHERE k=1)," +
          "sum(float_id(x)) FILTER (WHERE k=2),count(float_id(x)) FILTER (WHERE FALSE) " +
          "FROM f WHERE keep GROUP BY k ORDER BY k",
        [],
      );
      const values = [...rows].map((r) => r.map(show));
      rows.close();
      assert.deepEqual(calls, [5, 5]);
      assert.deepEqual(values, [
        ["0", "5", "NULL", "NULL", "0"],
        ["1", "5", "50", "NULL", "0"],
        ["2", "5", "NULL", "49", "0"],
      ]);
      assert.equal(rows.stats.paths.find((p) => p.path === "group/typed")?.rows, typedRows);
      return rows.cost;
    };
    const filtered = observeFiltered(20n);
    s.setWorkMem(1);
    assert.equal(observeFiltered(1n), filtered);
    assert.deepEqual(observeFloats(1n), floating);
    assert.deepEqual(observe(), resident);
    assert.deepEqual(observe(tuple), pairs);
    assert.ok(take.mock.calls.length > 0);
    s.setMaxCost(500n);
    assert.equal(errOf(() => rowsOf(s, sql))?.code, "54P01");
  } finally {
    s.close();
    db.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

test("projected folds compact independent callback selections under both ceilings", () => {
  const calls: number[] = [];
  const submitted: bigint[] = [];
  let failAt = 0n;
  const b = Environment.builder();
  b.registerFunction({
    name: "probe_row",
    argTypes: ["i64"],
    result: "i64",
    volatility: "immutable",
    cost: 5n,
    kernel: (_ctx, args) => {
      const x = args[0]!;
      if (x.kind === "int" && x.int === failAt)
        throw new EngineError("invalid_parameter_value", "probe failed");
      return x;
    },
  });
  b.registerFunction({
    name: "probe",
    argTypes: ["i64"],
    result: "i64",
    volatility: "immutable",
    cost: 5n,
    laneKernel: (_ctx, args, out) => {
      const values = args[0] as BigInt64Array;
      calls.push(values.length);
      for (const [j, v] of values.entries()) {
        submitted.push(v);
        if (v === failAt)
          throw new HostLaneError(j, new EngineError("invalid_parameter_value", "probe failed"));
      }
      (out as BigInt64Array).set(values);
      values.fill(0n);
    },
  });
  const db = createMemoryDatabase({ environment: b.build() });
  const s = db.session({
    maxCost: 100_000n,
    lifetimeMaxCost: 1_000_000n,
    maxQueryMemoryBytes: 1_048_576n,
    capturePaths: true,
  });
  try {
    s.execute("CREATE TABLE t(id i32 PRIMARY KEY, k i32, v i64)");
    s.execute(
      "INSERT INTO t SELECT g,g%16,CASE WHEN g%7<>0 THEN g END FROM generate_series(1,513) g",
    );
    const body = "SELECT k,v FROM t WHERE k>=4 LIMIT 1024";
    for (const [prefix, from] of [
      ["", `(${body}) d`],
      [`WITH d AS MATERIALIZED (${body}) `, "d"],
      [`WITH d AS MATERIALIZED (${body}) `, "(SELECT v,k FROM d WHERE k>=4) p"],
    ]) {
      for (const grouped of [true, false]) {
        const sql = (expr: string) =>
          prefix +
          `SELECT ${grouped ? "k," : ""}sum(${expr}) FILTER (WHERE v>255),` +
          `sum(${expr}) FILTER (WHERE v<=255),count(*) FILTER (WHERE k>9),count(*) FROM ${from}` +
          (grouped ? " GROUP BY k ORDER BY k" : "");
        const want = rowsOf(s, sql("v"));
        calls.length = submitted.length = 0;
        const rows = s.query(sql("probe(v)"), []);
        assert.deepEqual([...rows], want);
        rows.close();
        assert.ok(largest(calls) > 1 && largest(calls) <= 256, sql("probe(v)"));
        assert.deepEqual(
          submitted.map(Number).sort((x, y) => x - y),
          Array.from({ length: 513 }, (_, i) => i + 1).filter((x) => x % 16 >= 4 && x % 7),
        );
        const path = rows.stats.paths.find(
          (p) => p.path === (grouped ? "group/typed" : "aggregate/typed"),
        );
        assert.equal(path?.materializedRows, 0n, sql("probe(v)"));
      }
    }
    // A partial answer remains live through its failing position.
    const sql = `SELECT k,sum(probe(v)) FILTER (WHERE v>255) FROM (${body}) d GROUP BY k`;
    const accepted = Array.from({ length: 258 }, (_, i) => i + 256).filter(
      (x) => x % 16 >= 4 && x % 7,
    );
    failAt = 500n;
    submitted.length = 0;
    assert.equal(errOf(() => rowsOf(s, sql))?.code, "22023");
    assert.deepEqual(
      submitted.map(Number),
      accepted.filter((x) => x <= 500),
    );
    // The sealed reader owes the complete projection even on an early
    // error. The inline reader owes only its reached position. Both
    // stop within the aggregate list, before the final count.
    for (failAt of [5n, 500n]) {
      for (const mode of ["MATERIALIZED", "NOT MATERIALIZED"]) {
        const observed = (name: string) => {
          const sql = `WITH p AS ${mode} (SELECT id,v FROM t WHERE id<>2 LIMIT 513)
            SELECT id,count(*) FILTER (WHERE v>100),sum(${name}(v)) FILTER (WHERE v>3),count(*)
            FROM (SELECT v,id FROM p WHERE id>3) d GROUP BY id`;
          const before = s.lifetimeCost();
          queryMemoryPeak.value = 0;
          assert.equal(errOf(() => rowsOf(s, sql))?.code, "22023");
          return { bytes: queryMemoryPeak.value, cost: s.lifetimeCost() - before };
        };
        submitted.length = 0;
        assert.deepEqual(observed("probe"), observed("probe_row"));
        assert.deepEqual(
          submitted.map(Number),
          Array.from({ length: Number(failAt) - 3 }, (_, i) => i + 4).filter((x) => x % 7),
        );
      }
    }
    // If the fold cannot stay resident, dispatch only from the spill
    // reader. No prefetched values from the rejected path can be lost.
    failAt = 0n;
    submitted.length = 0;
    s.setWorkMem(1);
    rowsOf(s, sql);
    assert.deepEqual(submitted.map(Number), accepted);
  } finally {
    s.close();
    db.close();
  }
});

test("mixed projected arguments keep their widths, NULLs and source positions under both ceilings", () => {
  const sizes: number[] = [];
  const submitted: number[] = [];
  const b = Environment.builder();
  b.registerFunction({
    name: "mixed_input",
    argTypes: ["i32", "f32", "f64"],
    result: "f64",
    volatility: "immutable",
    strict: false,
    cost: 3n,
    laneKernel: (_ctx, args, out, masks) => {
      const [id, x, y] = args;
      assert.ok(id instanceof Int32Array && x instanceof Float32Array && y instanceof Float64Array);
      sizes.push(id.length);
      for (let i = 0; i < id.length; i++) {
        const g: number = id[i]!;
        submitted.push(g);
        assert.equal(!!masks[1]?.[i], g % 5 === 0);
        assert.equal(!!masks[2]?.[i], g % 7 === 0);
        (out as Float64Array)[i] = (masks[1]?.[i] ? 0 : x[i]!) + (masks[2]?.[i] ? 0 : y[i]!);
      }
      // Subsequent consumers still read the original projection.
      x.fill(-1);
      y.fill(-1);
    },
  });
  const db = createMemoryDatabase({ environment: b.build() });
  const s = db.session({ maxCost: 100_000n, lifetimeMaxCost: 1_000_000n, capturePaths: true });
  try {
    s.execute("CREATE TABLE t(id i32 PRIMARY KEY, k i32, w i32, x f32, y f64)");
    s.execute(
      "INSERT INTO t SELECT g,g%4,CASE WHEN g%3<>0 THEN g%8 END," +
        "CASE WHEN g%5<>0 THEN g::f32 END,CASE WHEN g%7<>0 THEN g::f64 END FROM generate_series(1,777) g",
    );
    const accepted = Array.from({ length: 777 }, (_, i) => i + 1).filter(
      (g) => g % 4 === 1 || g % 4 === 2,
    );
    for (const mode of ["NOT MATERIALIZED", "MATERIALIZED"]) {
      const sql = (expr: string) =>
        `WITH p AS ${mode} (SELECT y,w,x,id,k FROM t WHERE k>0 LIMIT 1024)
         SELECT k,w,sum(${expr}+y) FILTER (WHERE k<3),count(x),sum(id),sum(x::f64+y)
         FROM (SELECT k,id,x,w,y FROM p WHERE id>0) d GROUP BY k,w ORDER BY k,w`;
      const expected = rowsOf(s, sql("coalesce(x::f64,0::f64)+coalesce(y,0::f64)"));
      submitted.length = sizes.length = 0;
      const q = s.query(sql("mixed_input(id,x,y)"), []);
      assert.deepEqual([...q], expected);
      q.close();
      assert.deepEqual(submitted, accepted);
      assert.ok(largest(sizes) > 1 && largest(sizes) <= 256);
      assert.equal(q.stats.paths.find((p) => p.path === "group/typed")?.materializedRows, 0n);
    }
  } finally {
    s.close();
    db.close();
  }
});

test("direct folds consume primitive results and submit only surviving positions", (t) => {
  const take = t.mock.method(HostBatch.prototype, "takeNumber");
  const fold = t.mock.method(HostBatch.prototype, "takeFold");
  const plain = t.mock.method(HostBatch.prototype, "take");
  const b = Environment.builder();
  const submitted: number[] = [];
  const boxed: number[] = [];
  b.registerType({
    name: "tagged",
    componentId: "test/tagged",
    class: "int64",
    input: (s: string) => BigInt(s.slice(1)),
    output: (v: bigint) => `#${v}`,
  });
  b.registerFunction({
    name: "tag_add",
    argTypes: ["tagged", "tagged"],
    result: "tagged",
    engineKernel: "int64_add",
  });
  b.registerFunction({
    name: "tag_id",
    argTypes: ["i32"],
    result: "tagged",
    volatility: "immutable",
    laneKernel: (_ctx, args, out) => {
      const ids = args[0] as Int32Array;
      const keys = [17n, 9007199254740992n, 9007199254740993n];
      for (let i = 0; i < ids.length; i++) (out as BigInt64Array)[i] = keys[ids[i]! % 3]!;
    },
  });
  b.registerFunction({
    name: "picked",
    argTypes: ["i32", "i32"],
    result: "i64",
    volatility: "immutable",
    strict: false,
    laneKernel: (_ctx, args, out, masks) => {
      const ids = args[0] as Int32Array;
      for (let i = 0; i < ids.length; i++) {
        const id = ids[i]!;
        submitted.push(id);
        assert.equal(Boolean(masks[1]?.[i]), id % 5 === 0);
        if (id === 557)
          throw new HostLaneError(i, new EngineError("invalid_parameter_value", "picked 557"));
        (out as BigInt64Array)[i] = 9007199254740993n;
      }
    },
  });
  b.registerFunction({
    name: "picked_batch",
    argTypes: ["i32"],
    result: "i32",
    volatility: "immutable",
    batchKernel: (_ctx, args, out) => {
      for (const id of args[0]!) {
        assert.equal(id.kind, "int");
        boxed.push(Number(id.int));
        out.push(id);
      }
    },
  });
  const db = createMemoryDatabase({ environment: b.build() });
  const s = db.session({ maxCost: 1_000_000n, lifetimeMaxCost: 10_000_000n });
  s.execute("CREATE TABLE t(id i32 PRIMARY KEY, k i32, v i32, keep boolean)");
  s.execute(
    "INSERT INTO t SELECT g,g%3,CASE WHEN g%5<>0 THEN g END,g%3=0 FROM generate_series(1,900) g",
  );
  const ids = Array.from({ length: 300 }, (_, i) => 3 * (i + 1));
  for (const pred of ["k<1", "keep"]) {
    submitted.length = boxed.length = 0;
    take.mock.resetCalls();
    plain.mock.resetCalls();
    const sum = oneVal(s, `SELECT sum(picked(id,v)) FROM t WHERE ${pred} GROUP BY k`);
    assert.equal(show(sum), String(300n * 9007199254740993n));
    assert.deepEqual(submitted, ids);
    assert.equal(take.mock.calls.length, 0);
    assert.equal(plain.mock.calls.length, 0);
    oneVal(s, `SELECT sum(picked_batch(id)+1) FROM t WHERE ${pred}`);
    assert.deepEqual(boxed, ids);
  }
  // One typed call nested under two arithmetic nodes, a boxed sibling,
  // and a nullable column. Verify the exact values entering the fold,
  // including NULL, and that no call went through the ordinary evaluator.
  const wide = 9007199254740993n;
  for (const group of ["", " GROUP BY k"]) {
    submitted.length = boxed.length = 0;
    fold.mock.resetCalls();
    plain.mock.resetCalls();
    const actual = oneVal(
      s,
      `SELECT sum((picked(id,v)-picked_batch(id))*3+v) FROM t WHERE keep${group}`,
    );
    const values = ids.map((id) => (id % 5 === 0 ? null : (wide - BigInt(id)) * 3n + BigInt(id)));
    assert.deepEqual(
      fold.mock.calls.map((c) => c.result),
      values,
    );
    assert.equal(show(actual), String(values.reduce<bigint>((sum, x) => sum + (x ?? 0n), 0n)));
    assert.equal(plain.mock.calls.length, 0);
    assert.deepEqual(submitted, ids);
    assert.deepEqual(boxed, ids);
  }
  // The first kept row has k=0, so its left branch traps before the
  // right sibling. Prefetching that sibling cannot add it to the debit.
  let prefixCost: bigint | undefined;
  for (const rhs of ["1", "picked_batch(id)"]) {
    fold.mock.resetCalls();
    const before = s.lifetimeCost();
    const sql = `SELECT sum(picked(id,v)/k + ${rhs}) FROM t WHERE keep`;
    assert.equal(errOf(() => oneVal(s, sql))?.code, "22012");
    // The all-typed tree fails in the window. The mixed tree fails
    // through the individual fold, with the same reached debit.
    assert.equal(fold.mock.calls.length, rhs === "1" ? 0 : 1);
    if (rhs !== "1") assert.ok(fold.mock.calls[0]?.error instanceof EngineError);
    const charged = s.lifetimeCost() - before;
    prefixCost ??= charged;
    assert.equal(charged, prefixCost);
  }
  const e = errOf(() => oneVal(s, "SELECT sum(picked(id,v)) FROM t WHERE k=2"));
  assert.equal(e?.message, "22023: picked 557");
  // A safe key and two adjacent wide keys must retain the declared type.
  take.mock.resetCalls();
  const rows = rowsOf(
    s,
    "SELECT tag_id(id),count(*) FROM t GROUP BY tag_id(id) ORDER BY tag_id(id)",
  );
  assert.deepEqual(
    rows.map((r) => r.map(show)),
    [
      ["#17", "300"],
      ["#9007199254740992", "300"],
      ["#9007199254740993", "300"],
    ],
  );
  assert.equal(take.mock.calls.filter((c) => typeof c.result === "bigint").length, 900);
  fold.mock.resetCalls();
  plain.mock.resetCalls();
  const high = oneVal(s, "SELECT max(tag_add(tag_id(id),tag_id(id))) FROM t");
  assert.equal(show(high), "#18014398509481986");
  assert.equal(fold.mock.calls.length, 0);
  assert.equal(plain.mock.calls.length, 0);
  s.close();
  db.close();
});

// copyLane copies its one argument lane to the output, sharing varbytes storage with the argument
// (the engine copies a varbytes result after the call).
function copyLane(calls: number[]): HostLaneKernel {
  return (_ctx, args, out) => {
    const inp = args[0]!;
    if (Array.isArray(out)) {
      const { blob, ends } = inp as VarLane;
      let start = 0;
      for (let i = 0; i < ends.length; i++) {
        out[i] = blob.subarray(start, ends[i]!);
        start = ends[i]!;
      }
      calls.push(ends.length);
      return;
    }
    if ("stride" in out) {
      const f = inp as FixedLane;
      if (f.stride !== out.stride) throw new Error(`stride ${f.stride} in, ${out.stride} out`);
      out.bytes.set(f.bytes);
      calls.push(f.bytes.length / f.stride);
      return;
    }
    (out as Exclude<LaneOut, FixedLane | Uint8Array[]>).set(inp as never);
    calls.push((inp as Uint8Array).length);
  };
}

test("every lane form round-trips", () => {
  const cols = [
    { name: "c_bool", typ: "bool", a: "true", b: "false", c: "true" },
    { name: "c_i16", typ: "i16", a: "-32768", b: "7", c: "32767" },
    { name: "c_i32", typ: "i32", a: "-2147483648", b: "0", c: "2147483647" },
    { name: "c_i64", typ: "i64", a: "-9223372036854775808", b: "42", c: "9223372036854775807" },
    { name: "c_f32", typ: "f32", a: "'-1.5'", b: "'NaN'", c: "'Infinity'" },
    { name: "c_f64", typ: "f64", a: "'-0'", b: "0.1", c: "'-Infinity'" },
    { name: "c_date", typ: "date", a: "'1970-01-02'", b: "'2026-12-07'", c: "'infinity'" },
    {
      name: "c_ts",
      typ: "timestamp",
      a: "'1970-01-01 00:00:01'",
      b: "'1999-12-31 23:59:59.999999'",
      c: "'-infinity'",
    },
    {
      name: "c_tstz",
      typ: "timestamptz",
      a: "'2000-01-01 00:00:00+00'",
      b: "'1960-06-30 12:00:00+00'",
      c: "'infinity'",
    },
    { name: "c_time", typ: "time", a: "'00:00:00'", b: "'12:34:56.789'", c: "'24:00:00'" },
    {
      name: "c_uuid",
      typ: "uuid",
      a: "'a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'",
      b: "'00000000-0000-0000-0000-000000000000'",
      c: "'ffffffff-ffff-ffff-ffff-ffffffffffff'",
    },
    { name: "c_text", typ: "text", a: "''", b: "'héllo'", c: "'a longer text value'" },
    { name: "c_bpchar", typ: "bpchar", a: "'ab  '", b: "'x'", c: "''" },
    { name: "c_bytea", typ: "bytea", a: "'\\x'", b: "'\\x00ff'", c: "'\\xdeadbeef'" },
    { name: "c_lint", typ: "lint", a: "'-5'", b: "'0'", c: "'2147483647'" },
    { name: "c_lfix", typ: "lfix", a: "'00000000'", b: "'deadbeef'", c: "'ffffffff'" },
    { name: "c_lvar", typ: "lvar", a: "''", b: "'any text'", c: "'é'" },
  ];
  const calls: number[] = [];
  const b = withLaneTypes();
  const defs = ["id i32 PRIMARY KEY", "v i32"];
  for (const c of cols) {
    b.registerFunction({
      name: "lane_id",
      argTypes: [c.typ],
      result: c.typ,
      laneKernel: copyLane(calls),
      volatility: "immutable",
    });
    defs.push(`${c.name} ${c.typ}`);
  }
  // A json or jsonpath argument resolves to no host function yet, so their lanes are checked as
  // results, from a text lane.
  for (const typ of ["json", "jsonpath"]) {
    b.registerFunction({
      name: `lane_${typ}`,
      argTypes: ["text"],
      result: typ,
      laneKernel: copyLane(calls),
    });
  }
  const stmts = [`CREATE TABLE r (${defs.join(", ")})`];
  const picks = [
    (c: { a: string }) => c.a,
    (c: { b: string }) => c.b,
    (c: { c: string }) => c.c,
    () => "NULL",
    (c: { a: string }) => c.a,
  ];
  picks.forEach((pick, id) => {
    const vals = [String(id + 1), String(100 - id)];
    for (const c of cols) vals.push(pick(c));
    stmts.push(`INSERT INTO r VALUES (${vals.join(", ")})`);
  });
  const s = dbExt(b.build(), stmts);
  const hostName = (v: Value): string => (v.kind === "host" ? v.type : "");
  for (const c of cols) {
    for (const order of ["id", "v"]) {
      const sql = `SELECT ${c.name}, lane_id(${c.name}) FROM r ORDER BY ${order}`;
      const rows = rowsOf(s, sql);
      assert.equal(rows.length, 5, sql);
      for (const [x, y] of rows) {
        assert.equal(y!.kind, x!.kind, sql);
        assert.equal(show(y!), show(x!), sql);
        assert.equal(hostName(y!), hostName(x!), sql);
        if (x!.kind === "f64" || x!.kind === "f32") {
          assert.ok(Object.is((x as { value: number }).value, (y as { value: number }).value));
        }
      }
    }
    // The same through a lone call.
    const v = oneVal(s, `SELECT lane_id(${c.name}) FROM r WHERE id = 2`);
    const w = oneVal(s, `SELECT ${c.name} FROM r WHERE id = 2`);
    assert.equal(show(v), show(w), c.typ);
  }
  for (const c of [
    { sql: `SELECT lane_json('{"b": 1,  "a": [2]}')`, want: `{"b": 1,  "a": [2]}` },
    // A jsonpath result is read through jsonpath_in: its canonical text (extensibility.md §4.2).
    { sql: "SELECT lane_jsonpath('$.a[*]')", want: '$."a"[*]' },
  ]) {
    assert.equal(show(oneVal(s, c.sql)), c.want, c.sql);
  }
  assert.ok(largest(calls) >= 2, `largest lane call ${largest(calls)}`);
});

test("a lane carries the class value", () => {
  // A lane holds each value as its class carries it (§4.2.1 "Lane forms"): a date its days since
  // 1970-01-01, a timestamp and a time their microseconds, an integer host type its value, a uuid its
  // 16 bytes, text its UTF-8, a host type its body.
  const toI64 =
    (read: (l: unknown, i: number) => bigint): HostLaneKernel =>
    (_ctx, args, out) => {
      const o = out as BigInt64Array;
      for (let i = 0; i < o.length; i++) o[i] = read(args[0], i);
    };
  const toBytea: HostLaneKernel = (_ctx, args, out) => {
    const inp = args[0]!;
    const o = out as Uint8Array[];
    for (let i = 0; i < o.length; i++) {
      if ("stride" in inp) {
        o[i] = inp.bytes.subarray(i * inp.stride, (i + 1) * inp.stride);
        continue;
      }
      const { blob, ends } = inp as VarLane;
      o[i] = blob.subarray(i > 0 ? ends[i - 1]! : 0, ends[i]!);
    }
  };
  const i32 = (l: unknown, i: number): bigint => BigInt((l as Int32Array)[i]!);
  const i64 = (l: unknown, i: number): bigint => (l as BigInt64Array)[i]!;
  const b = withLaneTypes();
  for (const [arg, result, kernel] of [
    ["date", "i64", toI64(i32)],
    ["timestamp", "i64", toI64(i64)],
    ["timestamptz", "i64", toI64(i64)],
    ["time", "i64", toI64(i64)],
    ["lint", "i64", toI64(i32)],
    ["bool", "i64", toI64((l, i) => BigInt((l as Uint8Array)[i]!))],
    ["uuid", "bytea", toBytea],
    ["text", "bytea", toBytea],
    ["lvar", "bytea", toBytea],
    ["lfix", "bytea", toBytea],
  ] as const) {
    b.registerFunction({ name: "carrier", argTypes: [arg], result, laneKernel: kernel });
  }
  const s = dbExt(b.build());
  for (const c of [
    { sql: "SELECT carrier('1970-01-11'::date)", want: "10" },
    { sql: "SELECT carrier('1969-12-31'::date)", want: "-1" },
    { sql: "SELECT carrier('1970-01-01 00:00:01.5'::timestamp)", want: "1500000" },
    { sql: "SELECT carrier('1970-01-01 00:00:02+00'::timestamptz)", want: "2000000" },
    { sql: "SELECT carrier('00:01:00'::time)", want: "60000000" },
    { sql: "SELECT carrier('-7'::lint)", want: "-7" },
    { sql: "SELECT carrier(true)", want: "1" },
    {
      sql: "SELECT carrier('a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::uuid)",
      want: "\\xa0eebc999c0b4ef8bb6d6bb9bd380a11",
    },
    { sql: "SELECT carrier('hé'::text)", want: "\\x68c3a9" },
    { sql: "SELECT carrier('xy'::lvar)", want: "\\x7879" },
    { sql: "SELECT carrier('01020304'::lfix)", want: "\\x01020304" },
  ]) {
    assert.equal(show(oneVal(s, c.sql)), c.want, c.sql);
  }
});

test("a host function over the preloaded uuid resolves", () => {
  // uuid is a preloaded type, not a builder entry: building the Environment keeps it in a host
  // function's signature, so a uuid argument and result resolve — with host types registered too, so
  // building re-points the signatures.
  const b = withLaneTypes();
  b.registerFunction({
    name: "uuid_echo",
    argTypes: ["uuid"],
    result: "uuid",
    kernel: (_ctx, args) => args[0]!,
  });
  b.registerFunction({
    name: "uuid_echo_lane",
    argTypes: ["uuid"],
    result: "uuid",
    laneKernel: (_ctx, args, out) => (out as FixedLane).bytes.set((args[0] as FixedLane).bytes),
  });
  const s = dbExt(b.build());
  const u = "a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11";
  for (const f of ["uuid_echo", "uuid_echo_lane"]) {
    assert.equal(show(oneVal(s, `SELECT ${f}('${u}'::uuid)`)), u, f);
  }
});

test("a text-family lane result is UTF-8 checked", () => {
  // A text-family result lane is checked as convert_from checks its input (extensibility.md §4.2.1
  // "The output"), failing at the invalid row with 22021; a bytea result is not checked.
  const bad: HostLaneKernel = (_ctx, args, out) => {
    const a = args[0] as BigInt64Array;
    const o = out as Uint8Array[];
    for (let i = 0; i < a.length; i++) {
      if (a[i] === 3n) o[i] = new Uint8Array([0x61, 0xc3, 0x28]);
      else if (a[i] === 4n) o[i] = new Uint8Array([0x61, 0, 0x62]);
      // Valid text of every result type: a json or jsonpath result is then read through its type's
      // input after the UTF-8 check (extensibility.md §4.2).
      else o[i] = new TextEncoder().encode("1");
    }
  };
  const b = Environment.builder();
  for (const typ of ["text", "bpchar", "json", "jsonpath", "bytea"]) {
    b.registerFunction({
      name: `lane_bad_${typ}`,
      argTypes: ["i64"],
      result: typ,
      laneKernel: bad,
      volatility: "immutable",
    });
  }
  const s = dbExt(b.build(), [
    "CREATE TABLE u (id i64 PRIMARY KEY)",
    "INSERT INTO u SELECT g FROM generate_series(1, 6) g",
  ]);
  for (const typ of ["text", "bpchar", "json", "jsonpath"]) {
    for (const c of [
      { where: "", want: 'invalid byte sequence for encoding "UTF8": 0xc3 0x28' },
      { where: " WHERE id <> 3", want: 'invalid byte sequence for encoding "UTF8": 0x00' },
    ]) {
      const sql = `SELECT id, lane_bad_${typ}(id) FROM u${c.where} ORDER BY id`;
      assert.equal(batchRun(s, sql), `error 22021 22021: ${c.want}`, sql);
    }
  }
  // A lone call fails the same way.
  assert.equal(
    batchRun(s, "SELECT lane_bad_text(3)"),
    'error 22021 22021: invalid byte sequence for encoding "UTF8": 0xc3 0x28',
  );
  assert.equal(rowsOf(s, "SELECT lane_bad_bytea(id) FROM u ORDER BY id").length, 6);
});

// A leading byte-order mark is kept, as convert_from keeps it.
test("a lane text result keeps a leading byte-order mark", () => {
  const b = Environment.builder();
  b.registerFunction({
    name: "bom",
    argTypes: ["i64"],
    result: "text",
    laneKernel: (_ctx, _args, out) => {
      (out as Uint8Array[])[0] = new Uint8Array([0xef, 0xbb, 0xbf, 0x61]);
    },
  });
  const v = oneVal(dbExt(b.build()), "SELECT bom(1)");
  assert.equal(v.kind === "text" ? v.text : "", "﻿a");
});
