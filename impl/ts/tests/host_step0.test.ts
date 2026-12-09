// Host seams of layout-classes step 0 the corpus cannot express (spec/design/layout-classes.md §13,
// CLAUDE.md §7): the inet extension registers no cast to a modified built-in type, only immutable
// functions, and casts that keep the body, so these use toy host types and functions. Mirrors
// impl/go/host_step0_test.go.
import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";
import {
  createDatabase,
  createMemoryDatabase,
  type Database,
  EngineError,
  Environment,
  type HostFunctionSpec,
  hostValue,
  openDatabase,
} from "../src/lib.ts";
import { parseDecimalLiteral } from "../src/kernels.ts";
import type { Session } from "../src/shared.ts";
import { decimalValue, intValue, render, timestampValue, type Value } from "../src/value.ts";
import { queryOutcome } from "./util.ts";

const UTF8 = new TextEncoder();
const UTF8_DECODE = new TextDecoder();

const scratch = mkdtempSync(join(tmpdir(), "jed-host-step0-"));
after(() => rmSync(scratch, { recursive: true, force: true }));

function bodyText(v: Value): string {
  if (v.kind !== "host") throw new Error("a host argument");
  return UTF8_DECODE.decode(v.body);
}

// stepEnv registers the toy types and functions of these tests: money2 (body = its text) with an
// assignment cast to numeric and an explicit cast to timestamp; up (body = its text) and lo (body =
// its text lowercased) with the implicit cast up → lo, which changes the body.
function stepEnv(...funcs: HostFunctionSpec[]): Environment {
  const b = Environment.builder();
  const ident = (s: string): Uint8Array => UTF8.encode(s);
  const lower = (s: string): Uint8Array => UTF8.encode(s.toLowerCase());
  const out = (body: Uint8Array): string => UTF8_DECODE.decode(body);
  b.registerType({ name: "money2", componentId: "test/money2", input: ident, output: out });
  b.registerType({ name: "up", componentId: "test/up", input: ident, output: out });
  b.registerType({ name: "lo", componentId: "test/lo", input: lower, output: out });
  const all: HostFunctionSpec[] = [
    {
      name: "m2_num",
      argTypes: ["money2"],
      result: "numeric",
      kernel: (_ctx, a) => decimalValue(parseDecimalLiteral(bodyText(a[0]!))),
      volatility: "immutable",
    },
    // 1.5 seconds after the timestamp epoch, whatever the body.
    {
      name: "m2_ts",
      argTypes: ["money2"],
      result: "timestamp",
      kernel: () => timestampValue(1_500_000n),
      volatility: "immutable",
    },
    {
      name: "to_lo",
      argTypes: ["up"],
      result: "lo",
      kernel: (_ctx, a) => hostValue("lo", UTF8.encode(bodyText(a[0]!).toLowerCase())),
      volatility: "immutable",
    },
    ...funcs,
  ];
  for (const f of all) b.registerFunction(f);
  b.registerCast({
    source: "money2",
    target: "numeric",
    function: "m2_num",
    context: "assignment",
  });
  b.registerCast({ source: "money2", target: "timestamp", function: "m2_ts", context: "explicit" });
  b.registerCast({ source: "up", target: "lo", function: "to_lo", context: "implicit" });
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

// stepText is the single value sql returns, rendered, or "NULL".
function stepText(s: Session, sql: string): string {
  const rows = rowsOf(s, sql);
  if (rows.length !== 1 || rows[0]!.length !== 1)
    throw new Error(`expected one scalar row for ${sql}`);
  const v = rows[0]![0]!;
  return v.kind === "null" ? "NULL" : render(v);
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

test("host cast to a type modifier", () => {
  // A registered cast to a built-in type written with a modifier coerces the cast function's result
  // to it, as the built-in cast does (host-types.md §5.2) — over a constant (folded) and a column.
  const s = dbExt(stepEnv(), [
    "CREATE TABLE m (id i32 PRIMARY KEY, v money2)",
    "INSERT INTO m VALUES (1, '123.456')",
    "CREATE TABLE n (id i32 PRIMARY KEY, d numeric(6,2))",
  ]);
  for (const [sql, want] of [
    ["SELECT CAST('123.456'::money2 AS numeric(6,2))::text", "123.46"],
    ["SELECT CAST(v AS numeric(6,2))::text FROM m", "123.46"],
    ["SELECT CAST(v AS numeric)::text FROM m", "123.456"],
    ["SELECT v::numeric(5,0)::text FROM m", "123"],
    [
      "SELECT CAST('x'::money2 AS timestamp(0)) = CAST(CAST('x'::money2 AS timestamp) AS timestamp(0))",
      "true",
    ],
    ["SELECT CAST(v AS timestamp(0)) <> CAST(v AS timestamp) FROM m", "true"],
    ["SELECT CAST(v AS timestamp(1)) = CAST(v AS timestamp) FROM m", "true"],
  ] as const) {
    assert.equal(stepText(s, sql), want, sql);
  }
  assert.equal(
    errCodeOf(() => rowsOf(s, "SELECT CAST('123.456'::money2 AS numeric(4,2))")),
    "22003",
  );
  assert.equal(
    errCodeOf(() => rowsOf(s, "SELECT CAST(v AS numeric(4,2)) FROM m")),
    "22003",
  );
  // The explicit cast stores into a column declared with a modifier, which it already fits.
  s.execute("INSERT INTO n SELECT id, v::numeric(6,2) FROM m");
  assert.equal(stepText(s, "SELECT d::text FROM n"), "123.46");
});

// countingFn is h(i64) -> i64 = a + 1 with the given name and volatility, counting its kernel calls.
function countingFn(
  name: string,
  volatility: "immutable" | "stable" | "volatile",
  calls: { n: number },
): HostFunctionSpec {
  return {
    name,
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, a) => {
      calls.n++;
      const v = a[0]!;
      if (v.kind !== "int") throw new Error("an int argument");
      return intValue(v.int + 1n);
    },
    volatility,
  };
}

test("host fold volatility", () => {
  // An immutable host call over constants folds — called once, at plan time, and charged nothing per
  // row; a stable or volatile one never folds (planner.md §3.7).
  const imm = { n: 0 };
  const stable = { n: 0 };
  const vol = { n: 0 };
  const s = dbExt(
    stepEnv(
      countingFn("h_imm", "immutable", imm),
      countingFn("h_stable", "stable", stable),
      countingFn("h_vol", "volatile", vol),
    ),
    ["CREATE TABLE t (id i32 PRIMARY KEY)", "INSERT INTO t VALUES (1), (2), (3)"],
  );
  const costOf = (sql: string): bigint => {
    const o = queryOutcome(s, sql);
    if (o.kind !== "query") throw new Error(`expected a query result for ${sql}`);
    return o.cost;
  };
  const base = costOf("SELECT 6 FROM t");
  for (const c of [
    { fn: "h_imm", calls: imm, want: 1, perRow: false, explains: "output=[6]" },
    { fn: "h_stable", calls: stable, want: 3, perRow: true, explains: "output=[h_stable(5)]" },
    { fn: "h_vol", calls: vol, want: 3, perRow: true, explains: "output=[h_vol(5)]" },
  ]) {
    const before = c.calls.n;
    const cost = costOf(`SELECT ${c.fn}(5) FROM t`);
    assert.equal(c.calls.n - before, c.want, `${c.fn}: kernel calls`);
    assert.equal(cost !== base, c.perRow, `${c.fn}: cost ${cost} against the constant's ${base}`);
    const rows = rowsOf(s, `EXPLAIN (VERBOSE, COSTS FALSE) SELECT ${c.fn}(5) FROM t`);
    const found = rows.some((r) =>
      r.some((v) => v.kind !== "null" && render(v).includes(c.explains)),
    );
    assert.ok(found, `${c.fn}: EXPLAIN VERBOSE lacks ${c.explains}`);
  }
});

// immGeo is geo_hash(i64) -> i64 = a * 10, IMMUTABLE, under the given semantic version.
function immGeo(version: number): HostFunctionSpec {
  return {
    name: "geo_hash",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, a) => {
      const v = a[0]!;
      if (v.kind !== "int") throw new Error("an int argument");
      return intValue(v.int * 10n);
    },
    volatility: "immutable",
    componentId: "com.example/geo_hash",
    semanticVersion: version,
  };
}

function geoEnv(version: number): Environment {
  const b = Environment.builder();
  b.registerFunction(immGeo(version));
  return b.build();
}

function openGeo(path: string, version: number): Database {
  return openDatabase(path, { skipFsync: true, environment: geoEnv(version) });
}

test("host folded call stays a dependency", () => {
  // A persisted CHECK, partial-index predicate and index key whose host call folds still record and
  // verify that dependency (planner.md §3.7, extensibility.md §8.1): a file reopened with a bumped
  // semantic version refuses the writes that evaluate them (XX002).
  for (const [name, stmts] of [
    ["check", ["CREATE TABLE t (id i64 PRIMARY KEY, a i64, CHECK (a < geo_hash(10)))"]],
    [
      "predicate",
      [
        "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
        "CREATE INDEX t_a ON t (a) WHERE a < geo_hash(10)",
      ],
    ],
    [
      "key",
      ["CREATE TABLE t (id i64 PRIMARY KEY, a i64)", "CREATE INDEX t_a ON t ((a + geo_hash(1)))"],
    ],
  ] as const) {
    const path = join(scratch, `folded_dep_${name}.jed`);
    const created = createDatabase(path, { skipFsync: true, environment: geoEnv(1) });
    for (const stmt of [...stmts, "INSERT INTO t VALUES (1, 9)"]) created.execute(stmt);
    created.close();
    let db = openGeo(path, 1);
    queryOutcome(db, "INSERT INTO t VALUES (2, 5)");
    db.close();
    db = openGeo(path, 2);
    try {
      assert.equal(
        errCodeOf(() => queryOutcome(db, "INSERT INTO t VALUES (3, 1)")),
        "XX002",
        name,
      );
    } finally {
      db.close();
    }
  }
});

test("host comparison converts values", () => {
  // The implicit cast reconciling two host types runs in every comparison form (host-types.md §5.2)
  // — up → lo lowercases the body, so a match below is found only when the up side is converted.
  const s = dbExt(stepEnv(), [
    "CREATE TABLE ups (id i32 PRIMARY KEY, v up)",
    "CREATE TABLE los (id i32 PRIMARY KEY, v lo)",
    "INSERT INTO ups VALUES (1, 'ABC'), (2, 'Xy'), (3, NULL)",
    "INSERT INTO los VALUES (1, 'abc'), (2, 'zz'), (3, 'xy')",
  ]);
  for (const [sql, want] of [
    ["SELECT 'ABC'::up = 'abc'::lo", "true"],
    ["SELECT 'ABC'::up IS NOT DISTINCT FROM 'abc'::lo", "true"],
    ["SELECT 'abc'::lo IS DISTINCT FROM 'ABC'::up", "false"],
    ["SELECT NULLIF('ABC'::up, 'abc'::lo)", "NULL"],
    ["SELECT NULLIF('ABC'::up, 'x'::lo)::text", "abc"],
    ["SELECT 'abc'::lo = ANY (ARRAY['ABC'::up, 'Q'::up])", "true"],
    ["SELECT 'ABC'::up = ANY (ARRAY['abc'::lo])", "true"],
    ["SELECT 'xy'::lo <> ALL (ARRAY['XY'::up])", "false"],
    ["SELECT count(*) FROM los WHERE v IN (SELECT v FROM ups)", "2"],
    ["SELECT count(*) FROM los WHERE v = ANY (SELECT v FROM ups)", "2"],
    ["SELECT count(*) FROM los WHERE v NOT IN (SELECT v FROM ups WHERE v IS NOT NULL)", "1"],
    ["SELECT count(*) FROM ups WHERE v IN (SELECT v FROM los)", "2"],
    ["SELECT count(*) FROM los l WHERE l.v IN (SELECT u.v FROM ups u WHERE u.id = l.id)", "1"],
    ["SELECT count(*) FROM los l WHERE l.v = ANY (SELECT u.v FROM ups u WHERE u.id <= l.id)", "2"],
  ] as const) {
    assert.equal(stepText(s, sql), want, sql);
  }
});
