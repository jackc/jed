// The host kernel context, non-strict registration and size-scaled cost
// (spec/design/builtin-registration.md §3.2 items 1–2, §3.1 item 3; extensibility.md §4.2.4) — the
// host seams the corpus (types/host_context_jed.test) cannot see: the registration defaults, that a
// call reuses its context rather than making one, every gating error, a failure the kernel ignores,
// how a NULL reaches each kernel form, that a registered cast stays strict, and that a speculative
// prefetch that uses its context is replayed row by row with a one-row call's rows and cost. Mirrors
// impl/go/host_context_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import { Meter } from "../src/cost.ts";
import type { HostContext } from "../src/host_context.ts";
import {
  createMemoryDatabase,
  EngineError,
  Environment,
  EnvironmentBuilder,
  type HostFunctionSpec,
  type Volatility,
} from "../src/lib.ts";
import type { Session } from "../src/shared.ts";
import { intValue, render, textValue, timestamptzValue, type Value } from "../src/value.ts";
import { queryOutcome } from "./util.ts";

function envWith(...specs: HostFunctionSpec[]): Environment {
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

function errOf(fn: () => unknown): EngineError {
  try {
    fn();
  } catch (e) {
    if (e instanceof EngineError) return e;
    throw e;
  }
  throw new Error("expected an error");
}

function show(v: Value): string {
  return v.kind === "null" ? "NULL" : render(v);
}

function renderRows(rows: Value[][]): string {
  return JSON.stringify(rows.map((r) => r.map(show)));
}

function asInt(v: Value): bigint {
  if (v.kind !== "int") throw new Error("expected an int");
  return v.int;
}

test("registration defaults: strict, no size cost", () => {
  const env = envWith(
    { name: "f", argTypes: ["i64"], result: "i64", kernel: (_ctx, a) => a[0]! },
    {
      name: "g",
      argTypes: ["i64"],
      result: "i64",
      kernel: (_ctx, a) => a[0]!,
      strict: false,
      sizeCost: 3n,
    },
  );
  const reg = env.hostFunctions()!;
  assert.equal(reg.functionAt(0).strict, true);
  assert.equal(reg.functionAt(0).perByte, 0n);
  assert.equal(reg.functionAt(1).strict, false);
  assert.equal(reg.functionAt(1).perByte, 3n);
  const e = errOf(() =>
    new EnvironmentBuilder().registerFunction({
      name: "h",
      argTypes: ["i64"],
      result: "i64",
      kernel: (_ctx, a) => a[0]!,
      sizeCost: -1n,
    }),
  );
  assert.equal(e.code(), "22023");
});

test("a call reuses its context: no per-call object", () => {
  // A batch-of-one call that charges, reserves and checks cancellation through its context: the
  // context lives in the call frame and is rebound per call, so every call sees the same object.
  const seen = new Set<HostContext>();
  const env = envWith({
    name: "f",
    argTypes: ["i64"],
    result: "i64",
    volatility: "immutable",
    kernel: (ctx, a) => {
      seen.add(ctx);
      ctx.charge(2n);
      ctx.reserveScalar(8n);
      ctx.checkCancel();
      return a[0]!;
    },
  });
  const hf = env.hostFunctions()!.functionAt(0);
  const m = new Meter();
  for (let i = 0; i < 200; i++) {
    const frame = hf.takeFrame();
    frame.args[0] = intValue(7n);
    frame.ctx.bindFunc(hf, null, null, m, null, hf.staticInfo, false);
    hf.callFrame(frame);
  }
  assert.equal(seen.size, 1);
  assert.equal(m.accrued, 400n);
  // Through the engine, a statement's calls share one context too.
  seen.clear();
  const s = dbExt(env, [
    "CREATE TABLE t (id i64 PRIMARY KEY)",
    "INSERT INTO t SELECT g FROM generate_series(1, 100) AS g",
  ]);
  rowsOf(s, "SELECT f(f(id)) FROM t");
  assert.ok(seen.size <= 2, `${seen.size} contexts`);
});

// contextReader is a host function (volatility v) whose kernel reads one session input: the time
// zone, the input collation, the transaction clock or the random source.
function contextReader(name: string, v: Volatility, input: string): HostFunctionSpec {
  let argTypes = ["i64"];
  let result = "i64";
  if (input === "collation") [argTypes, result] = [["text"], "text"];
  if (input === "clock") [argTypes, result] = [[], "timestamptz"];
  return {
    name,
    argTypes,
    result,
    volatility: v,
    kernel: (ctx, a) => {
      switch (input) {
        case "zone":
          return intValue(BigInt(ctx.timeZoneOffset(asInt(a[0]!))));
        case "collation":
          return textValue(ctx.collation());
        case "clock":
          return timestamptzValue(ctx.transactionTime());
      }
      const b = new Uint8Array(2);
      ctx.randomFill(b);
      return intValue(BigInt((b[0]! << 8) | b[1]!));
    },
  };
}

test("the context gates session inputs by volatility", () => {
  const b = new EnvironmentBuilder();
  for (const f of [
    contextReader("imm_zone", "immutable", "zone"),
    contextReader("imm_coll", "immutable", "collation"),
    contextReader("imm_clock", "immutable", "clock"),
    contextReader("imm_rand", "immutable", "random"),
    contextReader("stable_zone", "stable", "zone"),
    contextReader("stable_coll", "stable", "collation"),
    contextReader("stable_clock", "stable", "clock"),
    contextReader("stable_rand", "stable", "random"),
    contextReader("vol_rand", "volatile", "random"),
    contextReader("vol_zone", "volatile", "zone"),
  ]) {
    b.registerFunction(f);
  }
  // An aggregate declares no volatility, so it reads no session input.
  b.registerAggregate({
    name: "zone_agg",
    args: ["i64"],
    state: "i64",
    result: "i64",
    step: (ctx, state, a) => intValue(asInt(state) + BigInt(ctx.timeZoneOffset(asInt(a[0]!)))),
    initial: intValue(0n),
  });
  const s = dbExt(b.build(), [
    "CREATE TABLE t (id i64 PRIMARY KEY, s text)",
    "INSERT INTO t VALUES (1, 'x'), (2, 'y')",
  ]);
  for (const sql of [
    "SELECT imm_zone(id) FROM t",
    "SELECT imm_coll(s) FROM t",
    "SELECT imm_clock()",
    "SELECT imm_rand(id) FROM t",
    "SELECT stable_rand(id) FROM t",
    "SELECT zone_agg(id) FROM t",
    // A constant call of an immutable reader is not folded (its read fails) and fails at run time.
    "SELECT imm_zone(1)",
  ]) {
    const e = errOf(() => queryOutcome(s, sql));
    assert.equal(e.code(), "38004", sql);
    assert.match(e.message, /may read/, sql);
  }
  assert.equal(
    errOf(() => queryOutcome(s, "SELECT imm_zone(id) FROM t")).message,
    "38004: host function imm_zone reads the session time zone, which only a STABLE or VOLATILE registration may read",
  );
  assert.equal(
    errOf(() => queryOutcome(s, "SELECT stable_rand(id) FROM t")).message,
    "38004: host function stable_rand reads the random source, which only a VOLATILE registration may read",
  );
  for (const [sql, want] of [
    ["SELECT stable_zone(id) FROM t ORDER BY id", '[["0"],["0"]]'],
    ["SELECT vol_zone(id) FROM t ORDER BY id", '[["0"],["0"]]'],
    ["SELECT stable_coll(s) FROM t ORDER BY id", '[["C"],["C"]]'],
    ['SELECT stable_coll(s COLLATE "C") FROM t ORDER BY id', '[["C"],["C"]]'],
    ["SELECT stable_clock() = now()", '[["true"]]'],
  ] as const) {
    assert.equal(renderRows(rowsOf(s, sql)), want, sql);
  }
  // The random source is readable from a VOLATILE function.
  rowsOf(s, "SELECT vol_rand(id) FROM t");
});

test("a context failure the kernel ignores still fails the call", () => {
  const s = dbExt(
    envWith(
      {
        name: "ignore",
        argTypes: ["i64"],
        result: "i64",
        volatility: "immutable",
        kernel: (ctx, a) => {
          try {
            ctx.charge(asInt(a[0]!));
          } catch {
            // the error is dropped
          }
          return a[0]!;
        },
      },
      {
        name: "negative",
        argTypes: ["i64"],
        result: "i64",
        volatility: "immutable",
        kernel: (ctx, a) => {
          ctx.charge(-1n);
          return a[0]!;
        },
      },
      {
        name: "ignore_zone",
        argTypes: ["i64"],
        result: "i64",
        volatility: "immutable",
        kernel: (ctx, a) => {
          try {
            ctx.timeZoneOffset(0n);
          } catch {
            // the error is dropped
          }
          return a[0]!;
        },
      },
    ),
    ["CREATE TABLE t (id i64 PRIMARY KEY)", "INSERT INTO t VALUES (1000)"],
  );
  s.setMaxCost(100n);
  assert.equal(errOf(() => queryOutcome(s, "SELECT ignore(id) FROM t")).code(), "54P01");
  assert.equal(errOf(() => queryOutcome(s, "SELECT negative(id) FROM t")).code(), "22023");
  assert.equal(errOf(() => queryOutcome(s, "SELECT ignore_zone(id) FROM t")).code(), "38004");
});

// A table t(id i64 PRIMARY KEY, a i64) of n rows (g, g), with a NULL where g % 10 = 0.
function batchDb(f: HostFunctionSpec, n: number): Session {
  return dbExt(envWith(f), [
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
    `INSERT INTO t SELECT g, CASE WHEN g % 10 = 0 THEN NULL ELSE g END FROM generate_series(1, ${n}) AS g`,
  ]);
}

test("a non-strict function's NULL reaches every kernel form", () => {
  // Each form returns -1 for a NULL argument and the argument otherwise; the lane kernel records
  // whether its NULL mask marked any row.
  let laneSawNulls = false;
  const base = { name: "nz", argTypes: ["i64"], result: "i64", volatility: "immutable" as const };
  const forms: Record<string, HostFunctionSpec> = {
    row: {
      ...base,
      strict: false,
      kernel: (_ctx, a) => (a[0]!.kind === "null" ? intValue(-1n) : a[0]!),
    },
    batch: {
      ...base,
      strict: false,
      batchKernel: (_ctx, a, out) => {
        for (const v of a[0]!) out.push(v.kind === "null" ? intValue(-1n) : v);
      },
    },
    lane: {
      ...base,
      strict: false,
      laneKernel: (_ctx, a, out, nulls) => {
        const inp = a[0] as BigInt64Array;
        const o = out as BigInt64Array;
        const mask = nulls[0];
        for (let i = 0; i < inp.length; i++) {
          let v = inp[i]!;
          if (mask != null && mask[i] !== 0) {
            if (v !== 0n)
              throw new EngineError("invalid_parameter_value", "a NULL row is not zero");
            laneSawNulls = true;
            v = -1n;
          }
          o[i] = v;
        }
      },
    },
  };
  for (const [name, f] of Object.entries(forms)) {
    const s = batchDb(f, 200);
    for (const sql of [
      "SELECT id, nz(a) FROM t", // in hand: prefetched
      "SELECT id, nz(a) FROM t ORDER BY id", // pulled
      "SELECT sum(nz(a)) FROM t", // an aggregate operand
    ]) {
      const rows = rowsOf(s, sql);
      if (sql.startsWith("SELECT sum")) {
        // 1..200 less the multiples of ten (2100), and -1 for each of the 20 NULLs.
        assert.equal(show(rows[0]![0]!), "17980", `${name} ${sql}`);
        continue;
      }
      for (const r of rows) {
        const id = asInt(r[0]!);
        const want = id % 10n === 0n ? -1n : id;
        assert.equal(asInt(r[1]!), want, `${name} ${sql}: row ${id}`);
      }
    }
  }
  assert.ok(laneSawNulls, "the lane kernel never saw a NULL row");
});

test("a registered cast stays strict", () => {
  let calls = 0;
  const b = new EnvironmentBuilder();
  // small is an int16-class host type: a cast is registered by the owner of its source or target.
  b.registerType({
    name: "small",
    componentId: "test/small",
    class: "int16",
    input: (text: string): bigint => BigInt(text.replace(/^\$/, "")),
    output: (v: bigint): string => `$${v}`,
  });
  b.registerFunction({
    name: "nz_bool",
    argTypes: ["small"],
    result: "bool",
    volatility: "immutable",
    strict: false,
    kernel: (_ctx, a) => {
      calls++;
      const v = a[0]!;
      return { kind: "bool", value: v.kind === "null" || (v as { int: bigint }).int !== 0n };
    },
  });
  b.registerCast({ source: "small", target: "bool", function: "nz_bool", context: "explicit" });
  const s = dbExt(b.build(), [
    "CREATE TABLE t (id i64 PRIMARY KEY, v small)",
    "INSERT INTO t VALUES (1, NULL), (2, '$3')",
  ]);
  assert.equal(
    renderRows(rowsOf(s, "SELECT CAST(v AS bool) FROM t ORDER BY id")),
    '[["NULL"],["true"]]',
  );
  assert.equal(calls, 1, "the cast's function ran for the NULL");
  // Called directly, the function receives the NULL.
  assert.equal(renderRows(rowsOf(s, "SELECT nz_bool(v) FROM t WHERE id = 1")), '[["true"]]');
});

// A host type's registered cast into time, a built-in with no scalar member (builtin-registration.md
// §7 step 6c item 5): the cast's function runs, and a time(p) target then rounds its result, as the
// built-in cast to that modifier does (host-types.md §5.2). Mirrors Go's TestHostCastIntoTime.
test("a registered cast into time applies, then the typmod", () => {
  const b = new EnvironmentBuilder();
  b.registerType({
    name: "small",
    componentId: "test/small",
    class: "int16",
    input: (text: string): bigint => BigInt(text.replace(/^\$/, "")),
    output: (v: bigint): string => `$${v}`,
  });
  b.registerFunction({
    name: "small_time",
    argTypes: ["small"],
    result: "time",
    volatility: "immutable",
    kernel: (_ctx, a) => ({
      kind: "time",
      micros: (a[0] as { int: bigint }).int * 1_000_000n + 123_456n,
    }),
  });
  b.registerCast({
    source: "small",
    target: "time",
    function: "small_time",
    context: "assignment",
  });
  const s = dbExt(b.build(), [
    "CREATE TABLE t (id i64 PRIMARY KEY, v small, w time(2))",
    "INSERT INTO t VALUES (1, '$3', NULL), (2, NULL, NULL)",
  ]);
  assert.equal(
    renderRows(rowsOf(s, "SELECT CAST(v AS time), v::time(1), v::time(0) FROM t ORDER BY id")),
    '[["00:00:03.123456","00:00:03.1","00:00:03"],["NULL","NULL","NULL"]]',
  );
  // The assignment cast, then the column's typmod.
  assert.equal(
    renderRows(rowsOf(s, "UPDATE t SET w = v RETURNING w")),
    '[["00:00:03.12"],["NULL"]]',
  );
});

// batchRun is a statement's rows (or affected count) + cost, or its error code + message.
function batchRun(s: Session, sql: string): string {
  try {
    const o = queryOutcome(s, sql);
    if (o.kind === "statement") return `affected ${o.rowsAffected} cost ${o.cost}`;
    return `rows ${renderRows(o.rows)} cost ${o.cost}`;
  } catch (e) {
    if (e instanceof EngineError) return `error ${e.code()} ${e.message}`;
    throw e;
  }
}

function siteRun(s: Session, sql: string, after: string): string {
  let r = batchRun(s, sql);
  if (after !== "") r += ` | ${batchRun(s, after)}`;
  return r;
}

// host_twice at the in-hand and pulled prefetch sites (host_lane.test.ts's laneSiteQueries).
const siteQueries: { sql: string; after: string }[] = [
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
    sql:
      "MERGE INTO t USING (SELECT g AS id, g * 3 AS v FROM generate_series(1, 250) AS g) AS s ON t.id = s.id " +
      "WHEN MATCHED AND s.id % 7 <> 0 THEN UPDATE SET a = host_twice(s.v) WHEN NOT MATCHED THEN INSERT VALUES (s.id, s.v)",
    after: "SELECT * FROM t ORDER BY id",
  },
  { sql: "SELECT id, a + 1 FROM t WHERE host_twice(a) > 100", after: "" },
  { sql: "SELECT sum(host_twice(a)), max(host_twice(id)) FROM t", after: "" },
  { sql: "SELECT id % 4, sum(host_twice(a)) FROM t GROUP BY id % 4 ORDER BY 1", after: "" },
];

test("a speculative context use is replayed row by row", () => {
  // A batch kernel that charges per row: the first prefetch is speculative and abandoned at its first
  // charge, and every later row is a one-row call, so rows and cost equal the row kernel's.
  const charging = (calls: number[]): HostFunctionSpec => ({
    name: "host_twice",
    argTypes: ["i64"],
    result: "i64",
    volatility: "immutable",
    batchKernel: (ctx, a, out) => {
      calls.push(a[0]!.length);
      for (const v of a[0]!) {
        ctx.charge(3n);
        out.push(intValue(asInt(v) * 2n));
      }
    },
  });
  const chargingRow: HostFunctionSpec = {
    name: "host_twice",
    argTypes: ["i64"],
    result: "i64",
    volatility: "immutable",
    kernel: (ctx, a) => {
      ctx.charge(3n);
      return intValue(asInt(a[0]!) * 2n);
    },
  };
  for (const c of siteQueries) {
    for (const budget of [0n, 400n]) {
      const calls: number[] = [];
      const batched = batchDb(charging(calls), 200);
      const single = batchDb(chargingRow, 200);
      batched.setMaxCost(budget);
      single.setMaxCost(budget);
      const l = siteRun(batched, c.sql, c.after);
      const r = siteRun(single, c.sql, c.after);
      assert.equal(l, r, `${c.sql} (budget ${budget})`);
      // Each call site speculates once at most: its first prefetch is abandoned and the site is
      // disabled for the rest of the statement.
      const batches = calls.filter((n) => n > 1).length;
      const sites = c.sql.split("host_twice").length - 1;
      assert.ok(batches <= sites, `${c.sql}: ${batches} multi-row calls over ${sites} call sites`);
    }
  }
});
