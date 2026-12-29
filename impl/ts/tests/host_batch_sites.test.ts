// Host seams of layout-classes step 0 (second half, spec/design/layout-classes.md §13) that the
// corpus cannot see: which rows a kernel is called with at the batching sites of extensibility.md
// §4.2.1 (in-hand mutation sites, per-value cast loops, the WHERE over rows in hand, aggregate
// operands), the call path's floor (reused argument storage, a host result bound in place), and a
// registered assignment cast into a built-in target (host-types.md §5.2). Every batching test checks
// the batch kernel against the single-row kernel — rows, cost, errors and table state identical — and
// that the batch kernel was really called over more than one row. Mirrors
// impl/go/host_batch_sites_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  createMemoryDatabase,
  EngineError,
  Environment,
  type HostFunctionSpec,
  hostValue,
} from "../src/lib.ts";
import { parseDecimalLiteral } from "../src/kernels.ts";
import type { Session } from "../src/shared.ts";
import { decimalValue, intValue, render, timestampValue, type Value } from "../src/value.ts";
import { HOST_BATCH_ROWS } from "../src/host_batch.ts";
import { queryOutcome } from "./util.ts";

const UTF8 = new TextEncoder();
const UTF8_DECODE = new TextDecoder();

function asInt(v: Value): bigint {
  if (v.kind !== "int") throw new Error("expected int arg");
  return v.int;
}

function bodyText(v: Value): string {
  if (v.kind !== "host") throw new Error("a host argument");
  return UTF8_DECODE.decode(v.body);
}

function regWith(...specs: HostFunctionSpec[]): Environment {
  const b = Environment.builder();
  for (const s of specs) b.registerFunction(s);
  return b.build();
}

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

function errCodeOf(fn: () => unknown): string {
  try {
    fn();
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    throw e;
  }
  return "";
}

function show(v: Value): string {
  return v.kind === "null" ? "NULL" : render(v);
}

// batchRun is a statement's rows (or affected count) + cost, or its error code + message, rendered
// for comparison.
function batchRun(s: Session, sql: string): string {
  try {
    const o = queryOutcome(s, sql);
    if (o.kind === "statement") return `affected ${o.rowsAffected} cost ${o.cost}`;
    return `rows ${JSON.stringify(o.rows.map((r) => r.map(show)))} cost ${o.cost}`;
  } catch (e) {
    if (e instanceof EngineError) return `error ${e.code()} ${e.message}`;
    throw e;
  }
}

// siteRun is a statement's outcome followed by the table's contents afterwards.
function siteRun(s: Session, sql: string, after: string): string {
  let r = batchRun(s, sql);
  if (after !== "") r += ` | ${batchRun(s, after)}`;
  return r;
}

// largest is the largest batch a kernel was called with.
function largest(sizes: number[]): number {
  return sizes.reduce((m, n) => Math.max(m, n), 0);
}

// host_twice(i64) -> i64 as a BATCH kernel: doubles each row; throws at the row whose value is
// `failAt`. Records each call's row count.
function twiceBatched(
  calls: number[],
  volatility: "immutable" | "volatile",
  failAt: bigint | null,
): HostFunctionSpec {
  return {
    name: "host_twice",
    argTypes: ["i64"],
    result: "i64",
    batchKernel: (_ctx, args, out) => {
      calls.push(args[0]!.length);
      for (const v of args[0]!) {
        const x = asInt(v);
        if (x === failAt)
          throw new EngineError("invalid_parameter_value", `host_twice refuses ${x}`);
        out.push(intValue(x * 2n));
      }
    },
    volatility,
    cost: 5n,
  };
}

// The same function as a SINGLE-ROW kernel — the batch-of-one reference.
function twiceRow(calls: number[], failAt: bigint | null): HostFunctionSpec {
  return {
    name: "host_twice",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, args) => {
      calls.push(1);
      const x = asInt(args[0]!);
      if (x === failAt) throw new EngineError("invalid_parameter_value", `host_twice refuses ${x}`);
      return intValue(x * 2n);
    },
    volatility: "immutable",
    cost: 5n,
  };
}

// A table t(id i64 PRIMARY KEY, a i64) of `n` rows (g, g), with `a` NULL where g % 10 = 0.
function batchDb(f: HostFunctionSpec, n: number): Session {
  return dbExt(regWith(f), [
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
    `INSERT INTO t SELECT g, CASE WHEN g % 10 = 0 THEN NULL ELSE g END FROM generate_series(1, ${n}) AS g`,
  ]);
}

// Statements whose host call sits at one of the new batching sites. Each runs against a fresh t of
// 200 rows; the follow-up query reads the resulting table state.
const batchSiteStatements: { name: string; sql: string; after: string }[] = [
  {
    name: "update set",
    sql: "UPDATE t SET a = host_twice(a) WHERE id > 3",
    after: "SELECT * FROM t ORDER BY id",
  },
  {
    name: "update set two calls",
    sql: "UPDATE t SET a = host_twice(a) + host_twice(id)",
    after: "SELECT * FROM t ORDER BY id",
  },
  {
    name: "update returning",
    sql: "UPDATE t SET a = a + 1 WHERE id % 3 = 0 RETURNING id, host_twice(a), host_twice(old.a)",
    after: "SELECT * FROM t ORDER BY id",
  },
  {
    name: "delete returning",
    sql: "DELETE FROM t WHERE id < 150 RETURNING host_twice(a)",
    after: "SELECT * FROM t ORDER BY id",
  },
  {
    name: "insert select returning",
    sql: "INSERT INTO t SELECT g + 1000, g FROM generate_series(1, 120) AS g RETURNING host_twice(a)",
    after: "SELECT count(*) FROM t",
  },
  {
    name: "on conflict returning",
    sql: "INSERT INTO t SELECT g, g FROM generate_series(150, 260) AS g ON CONFLICT (id) DO UPDATE SET a = 7 RETURNING host_twice(a)",
    after: "SELECT * FROM t ORDER BY id",
  },
  {
    name: "merge source",
    sql:
      "MERGE INTO t USING (SELECT g AS id, g * 3 AS v FROM generate_series(1, 250) AS g) AS s ON t.id = s.id " +
      "WHEN MATCHED AND s.id % 7 <> 0 THEN UPDATE SET a = host_twice(s.v) WHEN NOT MATCHED THEN INSERT VALUES (s.id, s.v)",
    after: "SELECT * FROM t ORDER BY id",
  },
  {
    name: "where over joined rows",
    sql: "SELECT x.id FROM t AS x JOIN t AS y ON x.id = y.id WHERE host_twice(x.a) > 100",
    after: "",
  },
  {
    name: "single-relation where",
    sql: "SELECT id, a + 1 FROM t WHERE host_twice(a) > 100",
    after: "",
  },
  {
    name: "aggregate operand",
    sql: "SELECT sum(host_twice(a)), max(host_twice(id)) FROM t",
    after: "",
  },
  {
    name: "grouped operand",
    sql: "SELECT id % 4, sum(host_twice(a)) FROM t GROUP BY id % 4 ORDER BY 1",
    after: "",
  },
  {
    name: "grouping sets",
    sql: "SELECT id % 2, id % 3, count(host_twice(a)) FROM t GROUP BY ROLLUP (id % 2, id % 3) ORDER BY 1, 2",
    after: "",
  },
];

test("batch mutation and buffer sites match the row kernel", () => {
  for (const c of batchSiteStatements) {
    for (const budget of [0n, 1_000_000n]) {
      const calls: number[] = [];
      const batched = batchDb(twiceBatched(calls, "immutable", null), 200);
      const single = batchDb(twiceRow([], null), 200);
      if (budget > 0n) {
        batched.setMaxCost(budget);
        single.setMaxCost(budget);
      }
      const b = siteRun(batched, c.sql, c.after);
      const r = siteRun(single, c.sql, c.after);
      assert.ok(!b.startsWith("error"), `${c.name} (budget ${budget}): ${b.slice(0, 300)}`);
      assert.equal(b, r, `${c.name} (budget ${budget})`);
      assert.ok(
        largest(calls) >= 2,
        `${c.name} (budget ${budget}): largest kernel batch ${largest(calls)}, want a prefetched batch`,
      );
    }
  }
});

test("direct aggregate operands and keys batch within a leaf under both ceilings", () => {
  const calls: number[] = [];
  const db = createMemoryDatabase({ environment: regWith(twiceBatched(calls, "immutable", 57n)) });
  const s = db.session({
    capturePlan: true,
    capturePaths: true,
    maxCost: 1_000_000n,
    lifetimeMaxCost: 10_000_000n,
    maxQueryMemoryBytes: 1_048_576n,
  });
  s.execute("CREATE TABLE t(id i32 PRIMARY KEY, a i64)");
  s.execute("INSERT INTO t SELECT g, g%64 FROM generate_series(1,1024) g");
  // The rejected row can end a speculative chunk. Its failure must not
  // escape or disable prefetch for the following calls.
  for (const [sql, count, path] of [
    ["SELECT sum(host_twice(a)) FROM t WHERE a<>57", 1, "aggregate/column"],
    ["SELECT count(*) FROM t WHERE a<>57 GROUP BY host_twice(a)", 63, "group/column"],
  ] as const) {
    calls.length = 0;
    const rows = s.query(sql, []);
    assert.equal([...rows].length, count);
    rows.close();
    assert.ok(
      rows.stats.paths.some((p) => p.path === path),
      sql,
    );
    assert.ok(largest(calls) > 1 && largest(calls) <= 256, sql);
  }
  s.close();
  db.close();
});

test("batch mutation sites raise at the scalar row", () => {
  // The kernel refuses a = 57 (row 57). With an earlier per-row error in the same evaluation
  // (division by zero at id = 40) the earlier row still wins, exactly as the single-row kernel
  // orders them.
  for (const sql of [
    "UPDATE t SET a = host_twice(a)",
    "UPDATE t SET a = 1 / (id - 40) + host_twice(a)",
    "UPDATE t SET a = host_twice(a) + 1 / (id - 60)",
    "UPDATE t SET a = a + 0 RETURNING host_twice(a)",
    "DELETE FROM t RETURNING 1 / (id - 40), host_twice(a)",
    "MERGE INTO t USING (SELECT g AS id, g AS v FROM generate_series(1, 200) AS g) AS s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = host_twice(s.v)",
    "SELECT x.id FROM t AS x JOIN t AS y ON x.id = y.id WHERE host_twice(x.a) > 0",
    "SELECT sum(host_twice(a)) FROM t",
  ]) {
    const batched = batchDb(twiceBatched([], "immutable", 57n), 200);
    const single = batchDb(twiceRow([], 57n), 200);
    const after = "SELECT * FROM t ORDER BY id";
    const b = siteRun(batched, sql, after);
    const r = siteRun(single, sql, after);
    assert.ok(b.startsWith("error"), `${sql}: ${b.slice(0, 300)}`);
    assert.equal(b, r, sql);
  }
});

test("batch mutation sites cost abort matches the row kernel", () => {
  // Under a ceiling the statement without its calls could just pay for plus 100 calls, the abort is
  // the single-row kernel's (same code, same message, same table).
  for (const c of [
    { sql: "UPDATE t SET a = host_twice(a)", base: "UPDATE t SET a = (a)" },
    {
      sql: "UPDATE t SET a = a + 0 RETURNING host_twice(a)",
      base: "UPDATE t SET a = a + 0 RETURNING (a)",
    },
    {
      sql: "MERGE INTO t USING (SELECT g AS id, g AS v FROM generate_series(1, 2000) AS g) AS s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = host_twice(s.v)",
      base: "MERGE INTO t USING (SELECT g AS id, g AS v FROM generate_series(1, 2000) AS g) AS s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = (s.v)",
    },
    {
      sql: "SELECT x.id FROM t AS x JOIN t AS y ON x.id = y.id WHERE host_twice(x.a) > 0",
      base: "SELECT x.id FROM t AS x JOIN t AS y ON x.id = y.id WHERE x.a + 0 > 0",
    },
    {
      sql: "SELECT id % 3, sum(host_twice(a)) FROM t GROUP BY id % 3",
      base: "SELECT id % 3, sum((a)) FROM t GROUP BY id % 3",
    },
  ]) {
    const probe = batchDb(twiceRow([], null), 2000);
    const budget = queryOutcome(probe, c.base).cost + 100n * 5n;
    const calls: number[] = [];
    const batched = batchDb(twiceBatched(calls, "immutable", null), 2000);
    const single = batchDb(twiceRow([], null), 2000);
    batched.setMaxCost(budget);
    single.setMaxCost(budget);
    const b = batchRun(batched, c.sql);
    const r = batchRun(single, c.sql);
    assert.ok(b.startsWith("error 54P01"), `${c.sql}: ${b.slice(0, 300)}`);
    assert.equal(b, r, c.sql);
    batched.setMaxCost(0n);
    single.setMaxCost(0n);
    assert.equal(
      batchRun(batched, "SELECT * FROM t ORDER BY id"),
      batchRun(single, "SELECT * FROM t ORDER BY id"),
      `${c.sql}: table state differs after the abort`,
    );
    // The kernel ran (the abort fell inside the site), never over more rows than the whole budget
    // could pay for.
    const speculated = calls.reduce((a, n) => a + n, 0);
    assert.ok(
      speculated > 0 && BigInt(speculated) <= budget / 5n + 1n,
      `${c.sql}: kernel ran over ${speculated} rows (calls ${calls}) under a budget of ${budget}`,
    );
  }
});

test("batch merge target-reading call stays batch-of-one", () => {
  // A MERGE SET call reading the target row is not prefetched: a source row's target rows are found
  // inside the matching loop.
  const calls: number[] = [];
  const s = batchDb(twiceBatched(calls, "immutable", null), 30);
  s.execute(
    "MERGE INTO t USING (SELECT g AS id FROM generate_series(1, 30) AS g) AS s ON t.id = s.id WHEN MATCHED THEN UPDATE SET a = host_twice(t.a)",
  );
  assert.equal(largest(calls), 1, `calls ${calls}`);
});

test("batch mutation sites: volatile and single-row kernels never prefetch", () => {
  for (const f of [
    (c: number[]) => twiceBatched(c, "volatile", null),
    (c: number[]) => twiceRow(c, null),
  ]) {
    const calls: number[] = [];
    const s = batchDb(f(calls), 40);
    s.execute("UPDATE t SET a = host_twice(a) WHERE id > 3");
    rowsOf(s, "DELETE FROM t RETURNING host_twice(a)");
    assert.equal(largest(calls), 1);
    // Every non-NULL row reached exactly once: 37 rows (4 NULL) updated, 40 (4 NULL) returned.
    assert.equal(calls.length, 33 + 36);
  }
});

// ── The per-value cast loops ────────────────────────────────────────────────────────────────────

// castEnv registers up (body = its text) and lo (body = its text lowercased) with the implicit cast
// up → lo through to_lo, as a batch kernel (counting its calls, refusing the body failAt) or a
// single-row kernel.
function castEnv(calls: number[], batched: boolean, failAt: string): Environment {
  const b = Environment.builder();
  const out = (body: Uint8Array): string => UTF8_DECODE.decode(body);
  b.registerType({
    name: "up",
    componentId: "test/up",
    input: (s) => UTF8.encode(s),
    output: out,
  });
  b.registerType({
    name: "lo",
    componentId: "test/lo",
    input: (s) => UTF8.encode(s.toLowerCase()),
    output: out,
  });
  const conv = (v: Value): Value => {
    const body = bodyText(v);
    if (body === failAt) throw new EngineError("invalid_parameter_value", `to_lo refuses ${body}`);
    return hostValue("lo", UTF8.encode(body.toLowerCase()));
  };
  const spec: HostFunctionSpec = batched
    ? {
        name: "to_lo",
        argTypes: ["up"],
        result: "lo",
        batchKernel: (_ctx, args, res) => {
          calls.push(args[0]!.length);
          for (const v of args[0]!) res.push(conv(v));
        },
        volatility: "immutable",
        cost: 5n,
      }
    : {
        name: "to_lo",
        argTypes: ["up"],
        result: "lo",
        kernel: (_ctx, args) => {
          calls.push(1);
          return conv(args[0]!);
        },
        volatility: "immutable",
        cost: 5n,
      };
  b.registerFunction(spec);
  b.registerCast({ source: "up", target: "lo", function: "to_lo", context: "implicit" });
  return b.build();
}

// castDb holds ups(id, v up) of n rows 'V<g>' (NULL every tenth), los(id, v lo) of the same values
// lowercased, and an empty sink(id, v lo).
function castDb(env: Environment, n: number): Session {
  return dbExt(env, [
    "CREATE TABLE ups (id i64 PRIMARY KEY, v up)",
    "CREATE TABLE los (id i64 PRIMARY KEY, v lo)",
    "CREATE TABLE sink (id i64 PRIMARY KEY, v lo)",
    `INSERT INTO ups SELECT g, CASE WHEN g % 10 = 0 THEN NULL ELSE CAST('V' || g AS up) END FROM generate_series(1, ${n}) AS g`,
    `INSERT INTO los SELECT g, CAST('v' || g AS lo) FROM generate_series(1, ${n}) AS g`,
  ]);
}

const castLoopStatements: { name: string; sql: string; after: string }[] = [
  {
    name: "insert select store cast",
    sql: "INSERT INTO sink SELECT id, v FROM ups",
    after: "SELECT * FROM sink ORDER BY id",
  },
  { name: "array cast", sql: "SELECT CAST(array_agg(v ORDER BY id) AS lo[]) FROM ups", after: "" },
  {
    name: "uncorrelated membership",
    sql: "SELECT count(*) FROM los WHERE v IN (SELECT v FROM ups)",
    after: "",
  },
  {
    name: "correlated membership",
    sql: "SELECT count(*) FROM los AS l WHERE l.id % 50 = 0 AND l.v = ANY (SELECT u.v FROM ups AS u WHERE u.id <= l.id)",
    after: "",
  },
];

test("batch cast loops match the row kernel", () => {
  for (const c of castLoopStatements) {
    for (const budget of [0n, 10_000_000n]) {
      const calls: number[] = [];
      const batched = castDb(castEnv(calls, true, ""), 1500);
      const single = castDb(castEnv([], false, ""), 1500);
      if (budget > 0n) {
        batched.setMaxCost(budget);
        single.setMaxCost(budget);
      }
      const b = siteRun(batched, c.sql, c.after);
      const r = siteRun(single, c.sql, c.after);
      assert.ok(!b.startsWith("error"), `${c.name} (budget ${budget}): ${b.slice(0, 300)}`);
      assert.equal(b, r, `${c.name} (budget ${budget})`);
      // Chunks of at most 1024 values, each one call over its non-NULL values.
      const got = largest(calls);
      assert.ok(got >= 2 && got <= HOST_BATCH_ROWS, `${c.name} (budget ${budget}): ${calls}`);
    }
  }
});

test("batch cast loops raise at the scalar value", () => {
  for (const c of castLoopStatements) {
    const batched = castDb(castEnv([], true, "V57"), 300);
    const single = castDb(castEnv([], false, "V57"), 300);
    const b = siteRun(batched, c.sql, c.after);
    const r = siteRun(single, c.sql, c.after);
    assert.ok(b.includes("to_lo refuses V57"), `${c.name}: ${b.slice(0, 300)}`);
    assert.equal(b, r, c.name);
  }
});

test("batch cast loops cost abort matches the row kernel", () => {
  // The store cast and the array cast guard per value; the abort is the single-row kernel's, and
  // the kernel ran over no more values than the headroom left at each chunk could pay for.
  for (const c of [
    { sql: "INSERT INTO sink SELECT id, v FROM ups", base: "SELECT id, v FROM ups" },
    {
      sql: "SELECT CAST(array_agg(v ORDER BY id) AS lo[]) FROM ups",
      base: "SELECT array_agg(v ORDER BY id) FROM ups",
    },
  ]) {
    const probe = castDb(castEnv([], false, ""), 1500);
    // A budget that runs out about 200 values into the cast loop.
    const budget = queryOutcome(probe, c.base).cost + 200n * 5n;
    const calls: number[] = [];
    const batched = castDb(castEnv(calls, true, ""), 1500);
    const single = castDb(castEnv([], false, ""), 1500);
    batched.setMaxCost(budget);
    single.setMaxCost(budget);
    const b = batchRun(batched, c.sql);
    const r = batchRun(single, c.sql);
    assert.ok(b.startsWith("error 54P01"), `${c.sql}: ${b.slice(0, 300)}`);
    assert.equal(b, r, c.sql);
    const speculated = calls.reduce((a, n) => a + n, 0);
    assert.ok(speculated <= 200 + 1, `${c.sql}: kernel ran over ${speculated} values`);
  }
});

// ── The call path's floor ───────────────────────────────────────────────────────────────────────

test("host call nested in arguments shares storage safely", () => {
  // A host call nested in another's arguments (and a call of the same function inside its own
  // arguments) evaluates through reusable call storage without disturbing the outer call's
  // arguments.
  const add: HostFunctionSpec = {
    name: "hadd",
    argTypes: ["i64", "i64"],
    result: "i64",
    kernel: (_ctx, a) => intValue(asInt(a[0]!) + asInt(a[1]!)),
    volatility: "stable",
  };
  const wide: HostFunctionSpec = {
    name: "hsum6",
    argTypes: ["i64", "i64", "i64", "i64", "i64", "i64"],
    result: "i64",
    batchKernel: (_ctx, a, out) => {
      for (let i = 0; i < a[0]!.length; i++) {
        let s = 0n;
        for (const col of a) s += asInt(col[i]!);
        out.push(intValue(s));
      }
    },
    volatility: "stable",
  };
  const s = dbExt(regWith(add, wide), [
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
    "INSERT INTO t SELECT g, g * 10 FROM generate_series(1, 50) AS g",
  ]);
  const rows = rowsOf(
    s,
    "SELECT id, hadd(hadd(a, 1), hadd(id, hadd(2, a))), hsum6(id, hadd(a, a), 1, 2, hsum6(1, 1, 1, 1, 1, id), a) FROM t ORDER BY id",
  );
  assert.equal(rows.length, 50);
  for (const r of rows) {
    const id = asInt(r[0]!);
    const a = id * 10n;
    assert.equal(asInt(r[1]!), a + 1n + (id + (2n + a)), `row ${id}`);
    assert.equal(asInt(r[2]!), id + 2n * a + 1n + 2n + (5n + id) + a, `row ${id}`);
  }
});

test("host call path reuses its argument and result storage", () => {
  // A batch-of-one call hands every row's kernel call the same argument storage: a single-row
  // kernel the same args array, a batch kernel the same columns and result buffer.
  const rowArgs = new Set<Value[]>();
  const batchArgs = new Set<Value[][]>();
  const batchCols = new Set<Value[]>();
  const batchOut = new Set<Value[]>();
  const row: HostFunctionSpec = {
    name: "rtwice",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, a) => {
      rowArgs.add(a);
      return intValue(asInt(a[0]!) * 2n);
    },
    volatility: "volatile",
  };
  const batch: HostFunctionSpec = {
    name: "btwice",
    argTypes: ["i64"],
    result: "i64",
    batchKernel: (_ctx, a, out) => {
      batchArgs.add(a);
      batchCols.add(a[0]!);
      batchOut.add(out);
      for (const v of a[0]!) out.push(intValue(asInt(v) * 2n));
    },
    // Volatile: never prefetched, so every row is a batch-of-one call.
    volatility: "volatile",
  };
  const s = dbExt(regWith(row, batch), [
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
    "INSERT INTO t SELECT g, g FROM generate_series(1, 40) AS g",
  ]);
  const rows = rowsOf(s, "SELECT rtwice(a), btwice(a) FROM t ORDER BY id");
  assert.equal(rows.length, 40);
  assert.equal(asInt(rows[39]![0]!), 80n);
  assert.equal(asInt(rows[39]![1]!), 80n);
  assert.equal(rowArgs.size, 1);
  assert.equal(batchArgs.size, 1);
  assert.equal(batchCols.size, 1);
  assert.equal(batchOut.size, 1);
});

test("host-typed result is bound in place", () => {
  // A kernel builds its host-typed result with hostValue (by name, no entry); the engine binds that
  // same value to the declared result type's entry rather than building a new one
  // (extensibility.md §4.2.1 "The call path's floor", host-types.md §3).
  const built: Value[] = [];
  const b = Environment.builder();
  b.registerType({
    name: "tag",
    componentId: "test/tag",
    input: (s) => UTF8.encode(s),
    output: (body) => `<${UTF8_DECODE.decode(body)}>`,
  });
  b.registerFunction({
    name: "mk",
    argTypes: ["text"],
    result: "tag",
    kernel: (_ctx, a) => {
      const v = hostValue("tag", UTF8.encode(a[0]!.kind === "text" ? a[0]!.text : ""));
      built.push(v);
      return v;
    },
    volatility: "volatile",
  });
  const s = dbExt(b.build(), [
    "CREATE TABLE t (id i32 PRIMARY KEY, v tag)",
    "INSERT INTO t VALUES (1, mk('x')), (2, 'y')",
  ]);
  const rows = rowsOf(s, "SELECT mk('z')");
  assert.equal(built.length, 2);
  // The kernel's own value object carries the declared type's entry: it was bound, not replaced.
  const own = built[1]!;
  assert.ok(own.kind === "host" && own.entry !== undefined && own.entry.name === "tag");
  assert.equal(render(rows[0]![0]!), "<z>");
  // The bound value stores, compares and renders as the registered type.
  const got = rowsOf(s, "SELECT v FROM t WHERE v = mk('x')");
  assert.equal(got.length, 1);
  assert.equal(render(got[0]![0]!), "<x>");
});

// ── Assignment cast from a host type into a built-in target ─────────────────────────────────────

// stepEnv registers money2 (body = its text) with an assignment cast to numeric and an explicit cast
// to timestamp (as tests/host_step0.test.ts).
function stepEnv(): Environment {
  const b = Environment.builder();
  b.registerType({
    name: "money2",
    componentId: "test/money2",
    input: (s) => UTF8.encode(s),
    output: (body) => UTF8_DECODE.decode(body),
  });
  b.registerFunction({
    name: "m2_num",
    argTypes: ["money2"],
    result: "numeric",
    kernel: (_ctx, a) => decimalValue(parseDecimalLiteral(bodyText(a[0]!))),
    volatility: "immutable",
  });
  // 1.5 seconds after the timestamp epoch, whatever the body.
  b.registerFunction({
    name: "m2_ts",
    argTypes: ["money2"],
    result: "timestamp",
    kernel: () => timestampValue(1_500_000n),
    volatility: "immutable",
  });
  b.registerCast({
    source: "money2",
    target: "numeric",
    function: "m2_num",
    context: "assignment",
  });
  b.registerCast({ source: "money2", target: "timestamp", function: "m2_ts", context: "explicit" });
  return b.build();
}

test("host assignment cast into a built-in target", () => {
  // money2 → numeric is an assignment cast, so a money2 value stores into a numeric column, field or
  // domain — through the cast, then the target's type modifier.
  const s = dbExt(stepEnv(), [
    "CREATE TABLE m (id i32 PRIMARY KEY, v money2)",
    "INSERT INTO m VALUES (1, '1.234'), (2, '2.345'), (3, NULL)",
    "CREATE DOMAIN pos AS numeric(6,2) CHECK (VALUE > 0)",
    "CREATE TYPE pair AS (x numeric(6,2), y i32)",
    "CREATE TABLE n (id i32 PRIMARY KEY, d numeric(6,2), p pos, c pair, e numeric(6,2) DEFAULT CAST('7.777' AS money2))",
  ]);
  for (const stmt of [
    "INSERT INTO n (id, d) SELECT id, v FROM m",
    "INSERT INTO n (id, d, p, c) VALUES (10, CAST('12.345' AS money2), CAST('1.111' AS money2), ROW(CAST('3.339' AS money2), 1))",
    "UPDATE n SET p = (SELECT v FROM m WHERE m.id = n.id) WHERE id < 10",
    "UPDATE n SET c = ROW(CAST('9.999' AS money2), 2) WHERE id = 2",
    "INSERT INTO n (id, d) VALUES (10, 0) ON CONFLICT (id) DO UPDATE SET d = CAST('4.444' AS money2)",
    "MERGE INTO n USING m ON n.id = m.id + 2 WHEN MATCHED THEN UPDATE SET e = m.v WHEN NOT MATCHED THEN INSERT (id, d) VALUES (m.id + 20, m.v)",
    "UPDATE n SET e = DEFAULT WHERE id = 1",
  ]) {
    s.execute(stmt);
  }
  const got = rowsOf(s, "SELECT id, d::text, p::text, c::text, e::text FROM n ORDER BY id").map(
    (r) => r.map(show),
  );
  assert.deepEqual(got, [
    ["1", "1.23", "1.23", "NULL", "7.78"],
    ["2", "2.35", "2.35", "(10.00,2)", "7.78"],
    ["3", "NULL", "NULL", "NULL", "1.23"],
    ["10", "4.44", "1.11", "(3.34,1)", "7.78"],
    ["22", "2.35", "NULL", "NULL", "7.78"],
    ["23", "NULL", "NULL", "NULL", "7.78"],
  ]);
  // The type modifier and the domain apply after the cast.
  assert.equal(
    errCodeOf(() => s.execute("INSERT INTO n (id, d) VALUES (30, CAST('12345.678' AS money2))")),
    "22003",
  );
  assert.equal(
    errCodeOf(() => s.execute("INSERT INTO n (id, p) VALUES (30, CAST('-1' AS money2))")),
    "23514",
  );
  // An explicit-only cast (money2 → timestamp) never applies on assignment.
  s.execute("CREATE TABLE ts (id i32 PRIMARY KEY, t timestamp)");
  for (const stmt of [
    "INSERT INTO ts VALUES (1, CAST('1' AS money2))",
    "INSERT INTO ts SELECT id, v FROM m",
    "UPDATE ts SET t = CAST('1' AS money2)",
    "CREATE TABLE td (id i32 PRIMARY KEY, t timestamp DEFAULT CAST('1' AS money2))",
  ]) {
    assert.equal(
      errCodeOf(() => s.execute(stmt)),
      "42804",
      stmt,
    );
  }
  // A stored generation expression's host functions, the cast's included, declare a component
  // identity (builtin-registration.md §7 step 7a); m2_num does not (42P17).
  assert.equal(
    errCodeOf(() =>
      s.execute(
        "CREATE TABLE g (id i32 PRIMARY KEY, m money2, n numeric GENERATED ALWAYS AS (m) STORED)",
      ),
    ),
    "42P17",
  );
});
