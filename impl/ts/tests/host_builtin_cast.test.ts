// Host casts between two built-in types (spec/design/layout-classes.md §13.9, host-types.md §5.2):
// what the corpus (types/host_builtin_cast_jed.test) cannot express — the registration errors and
// their order, a built-in statement unchanged by registering such casts, and the persisted index
// dependency across a reopen. Mirrors impl/go/host_builtin_cast_test.go.
import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";
import { Decimal } from "../src/decimal.ts";
import {
  createDatabase,
  createMemoryDatabase,
  type Database,
  EngineError,
  Environment,
  type HostFunctionSpec,
  openDatabase,
  type Value,
} from "../src/lib.ts";
import { boolValue, decimalValue, render } from "../src/value.ts";
import { queryOutcome } from "./util.ts";

const scratch = mkdtempSync(join(tmpdir(), "jed-host-builtin-cast-"));
after(() => rmSync(scratch, { recursive: true, force: true }));

// boolToDecimal is boolean → decimal (true 1, false 0), as the layouts extension's bool_to_decimal.
function boolToDecimal(componentId: string, semanticVersion: number): HostFunctionSpec {
  return {
    name: "bool_to_decimal",
    argTypes: ["bool"],
    result: "decimal",
    kernel: (a) => {
      const v = a[0]!;
      return decimalValue(Decimal.fromBigInt(v.kind === "bool" && v.value ? 1n : 0n));
    },
    volatility: "immutable",
    crossCore: true,
    componentId,
    semanticVersion,
  };
}

// i16ToBool is i16 → boolean (nonzero true), as the layouts extension's i16_to_bool.
function i16ToBool(): HostFunctionSpec {
  return {
    name: "i16_to_bool",
    argTypes: ["i16"],
    result: "bool",
    kernel: (a) => {
      const v = a[0]!;
      return boolValue(v.kind === "int" && v.int !== 0n);
    },
    volatility: "immutable",
    crossCore: true,
    componentId: "test/i16_to_bool",
  };
}

// builtinCastEnv registers the two casts between built-in types: boolean → decimal explicit (when
// withBoolCast) and i16 → boolean assignment. version is bool_to_decimal's semantic version.
function builtinCastEnv(withBoolCast: boolean, version: number): Environment {
  const b = Environment.builder()
    .registerFunction(boolToDecimal("test/bool_to_decimal", version))
    .registerFunction(i16ToBool());
  if (withBoolCast) {
    b.registerCast({
      source: "boolean",
      target: "decimal",
      function: "bool_to_decimal",
      context: "explicit",
    });
  }
  b.registerCast({
    source: "i16",
    target: "boolean",
    function: "i16_to_bool",
    context: "assignment",
  });
  return b.build();
}

// stateOf runs fn and returns the SQLSTATE it throws, "" when it succeeds.
function stateOf(fn: () => unknown): string {
  try {
    fn();
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    return `?${String(e)}`;
  }
  return "";
}

test("registering a cast between built-in types: errors and their order", () => {
  const b = Environment.builder();
  const ident = (a: Value[]): Value => a[0]!;
  for (const [name, arg, result] of [
    ["i16_i32", "i16", "i32"],
    ["bool_dec", "bool", "decimal"],
    ["i16_bool", "i16", "bool"],
    ["i32_i32", "i32", "i32"],
    ["date_i64", "date", "i64"],
    ["uuid_i64", "uuid", "i64"],
    ["jsonb_json", "jsonb", "json"],
  ] as const) {
    b.registerFunction({ name, argTypes: [arg], result, kernel: ident });
  }
  for (const [src, dst, fn, ctx, want] of [
    // The order is 42704, 42P17, 42883, 42710, then 0A000 (layout-classes.md §13.9 item 4).
    ["nope", "decimal", "bool_dec", "implicit", "42704"],
    ["boolean", "nope", "missing", "implicit", "42704"],
    ["i32", "int4", "missing", "implicit", "42P17"],
    ["i32", "i32", "i32_i32", "explicit", "42P17"],
    ["i16", "i32", "missing", "implicit", "42883"],
    ["boolean", "decimal", "missing", "implicit", "42883"],
    ["boolean", "decimal", "i16_bool", "explicit", "42883"],
    // A pair with a preloaded entry, in every context: 42710 before the implicit 0A000.
    ["i16", "i32", "i16_i32", "implicit", "42710"],
    ["i16", "i32", "i16_i32", "assignment", "42710"],
    ["smallint", "integer", "i16_i32", "explicit", "42710"],
    ["jsonb", "json", "jsonb_json", "explicit", "42710"],
    // A pair with none: implicit is 0A000, explicit and assignment are accepted.
    ["boolean", "decimal", "bool_dec", "implicit", "0A000"],
    ["date", "i64", "date_i64", "implicit", "0A000"],
    ["uuid", "i64", "uuid_i64", "implicit", "0A000"],
    ["boolean", "decimal", "bool_dec", "explicit", ""],
    ["i16", "boolean", "i16_bool", "assignment", ""],
    ["uuid", "i64", "uuid_i64", "explicit", ""],
    // A registered pair, in any context and spelling: 42710.
    ["boolean", "numeric", "bool_dec", "assignment", "42710"],
    ["bool", "decimal", "bool_dec", "implicit", "42710"],
    ["int2", "bool", "i16_bool", "explicit", "42710"],
  ] as const) {
    assert.equal(
      stateOf(() => b.registerCast({ source: src, target: dst, function: fn, context: ctx })),
      want,
      `registerCast(${src}, ${dst}, ${fn}, ${ctx})`,
    );
  }
});

// §13.9 item 6: with casts between built-in types registered (into decimal and boolean, the targets
// the explicit cast's probe runs for), every statement over built-in types gives the same rows, column
// types, error, EXPLAIN and cost as without them, apart from the statements a new cast makes succeed.
test("casts between built-in types leave built-in statements unchanged", () => {
  const setup = [
    "CREATE TABLE t (id i32 PRIMARY KEY, i i64, s i16, x text, d decimal(6,2), b boolean, f f64, ia i32[])",
    "INSERT INTO t VALUES (1, 5, 3, '2.5', 1.25, true, 0.5, '{1,0}'), (2, -7, 0, 't', NULL, false, NULL, NULL), (3, NULL, NULL, NULL, NULL, NULL, NULL, '{}')",
  ];
  const stmts = [
    "SELECT CAST(i AS decimal), i::numeric(8,3), s::decimal, d::decimal(4,1), f::decimal FROM t ORDER BY id",
    "SELECT x::decimal FROM t WHERE id = 1",
    "SELECT x::boolean FROM t WHERE id = 2",
    "SELECT CAST(i::i32 AS boolean), (id::i32)::boolean, b::boolean FROM t ORDER BY id",
    "SELECT 5::boolean, '1.5'::decimal, 7::decimal(4,1), NULL::boolean, (1 + 2)::decimal",
    "SELECT CAST(sum(i) AS decimal), CAST(count(*) AS decimal(6,1)) FROM t",
    "SELECT (SELECT max(i) FROM t)::decimal, (SELECT max(id) FROM t)::boolean",
    "SELECT CAST(i AS decimal) OVER () FROM t",
    "SELECT sum(i)::decimal OVER (ORDER BY id) FROM t ORDER BY id",
    "SELECT ia::decimal[], ia::boolean[] FROM t ORDER BY id",
    "SELECT b::decimal FROM t",
    "SELECT s::boolean FROM t",
    "SELECT b::i16 FROM t",
    "SELECT b = s FROM t",
    "SELECT CASE WHEN id = 1 THEN s ELSE b END FROM t",
    "SELECT COALESCE(b, s) FROM t",
    "INSERT INTO t (id, b) SELECT 9, i FROM t WHERE id = 1",
    "INSERT INTO t (id, b) VALUES (9, 1)",
    "UPDATE t SET d = i WHERE id = 1",
    "UPDATE t SET d = b WHERE id = 1",
    "EXPLAIN SELECT CAST(i AS decimal), s::decimal(5,1), x::boolean FROM t WHERE id = 1",
    "EXPLAIN (VERBOSE, COSTS FALSE) SELECT CAST(i AS decimal), s::decimal(5,1), x::boolean, ia::decimal[] FROM t WHERE i::decimal > 1",
  ];
  type Result = { rows: string; types: string[]; cost: bigint; err: string };
  const runAll = (environment: Environment): Result[] => {
    const s = createMemoryDatabase({ environment }).session();
    for (const q of setup) s.execute(q);
    return stmts.map((q): Result => {
      try {
        const o = queryOutcome(s, q);
        if (o.kind !== "query") return { rows: "", types: [], cost: o.cost, err: "" };
        const rows = o.rows
          .map((r) => r.map((v) => (v.kind === "null" ? "NULL" : render(v))).join("|"))
          .join("; ");
        return { rows, types: o.columnTypes, cost: o.cost, err: "" };
      } catch (e) {
        if (!(e instanceof EngineError)) throw e;
        return { rows: "", types: [], cost: 0n, err: `${e.code()}: ${e.message}` };
      }
    });
  };
  const base = runAll(new Environment());
  const withCasts = runAll(builtinCastEnv(true, 1));
  // The statements a registered cast makes succeed.
  const newlyOK = new Set(["SELECT b::decimal FROM t", "SELECT s::boolean FROM t"]);
  stmts.forEach((q, i) => {
    if (newlyOK.has(q)) {
      assert.ok(
        base[i]!.err !== "" && withCasts[i]!.err === "",
        `${q}: without the casts ${base[i]!.err}, with them ${withCasts[i]!.err}`,
      );
      return;
    }
    assert.deepEqual(withCasts[i], base[i], q);
  });
});

// ids is the id column of every row sql returns.
function ids(db: Database, sql: string): bigint[] {
  const o = queryOutcome(db, sql);
  assert.equal(o.kind, "query");
  return o.kind === "query" ? o.rows.map((r) => (r[0]!.kind === "int" ? r[0]!.int : -1n)) : [];
}

// A cast between built-in types in a persisted index expression records its function as a dependency
// (extensibility.md §8.1), exactly as a call does. On reopen with the same registration the index is
// used and maintained; with the function at another version a write is refused (XX002); with the cast
// no longer registered the expression no longer resolves, so a write that would maintain the index is
// refused with the cast's 42804, while a read that does not name it works.
test("a cast between built-in types is an index expression's dependency", () => {
  const path = join(scratch, "builtin_cast_index.jed");
  let db = createDatabase(path, { skipFsync: true, environment: builtinCastEnv(true, 1) });
  db.execute("CREATE TABLE t (id i64 PRIMARY KEY, b boolean)");
  db.execute("INSERT INTO t VALUES (1, true), (2, false)");
  db.execute("CREATE INDEX t_bd ON t ((b::decimal))");
  db.close();

  db = openDatabase(path, { skipFsync: true, environment: builtinCastEnv(true, 1) });
  assert.deepEqual(ids(db, "SELECT id FROM t WHERE b::decimal = 1"), [1n]);
  db.execute("INSERT INTO t VALUES (3, true)");
  assert.deepEqual(ids(db, "SELECT id FROM t WHERE b::decimal = 1 ORDER BY id"), [1n, 3n]);
  db.close();

  // The dependency is the function's identity: another version makes the index stale.
  db = openDatabase(path, { skipFsync: true, environment: builtinCastEnv(true, 2) });
  assert.deepEqual(ids(db, "SELECT id FROM t WHERE b::decimal = 1 ORDER BY id"), [1n, 3n]);
  assert.equal(
    stateOf(() => db.execute("INSERT INTO t VALUES (4, true)")),
    "XX002",
  );
  db.close();

  // The function still registered but not the cast, and then no extension at all.
  for (const env of [builtinCastEnv(false, 1), new Environment()]) {
    db = openDatabase(path, { skipFsync: true, environment: env });
    assert.deepEqual(ids(db, "SELECT id FROM t ORDER BY id"), [1n, 2n, 3n]);
    assert.equal(
      stateOf(() => db.execute("INSERT INTO t VALUES (4, true)")),
      "42804",
    );
    db.close();
  }
});

// A bare literal in a store is typed as that store types it without the cast (layout-classes.md §13.9
// item 5). With an i64 → boolean assignment cast registered, an integer literal in an INSERT … VALUES
// slot or a DEFAULT still adapts to the boolean column (42804), while in UPDATE … SET, ON CONFLICT DO
// UPDATE, MERGE … UPDATE and an INSERT … SELECT list it is an i64 expression and stores through the
// cast. Without the cast every one is 42804.
test("a bare literal in a store is typed as the store types it", () => {
  const withCast = Environment.builder()
    .registerFunction({
      name: "i64_to_bool",
      argTypes: ["i64"],
      result: "bool",
      kernel: (a) => {
        const v = a[0]!;
        return boolValue(v.kind === "int" && v.int !== 0n);
      },
      volatility: "immutable",
      crossCore: true,
      componentId: "test/i64_to_bool",
    })
    .registerCast({
      source: "i64",
      target: "boolean",
      function: "i64_to_bool",
      context: "assignment",
    })
    .build();
  const stmts: [string, boolean][] = [
    ["INSERT INTO t (id, b) VALUES (9, 0)", false],
    ["CREATE TABLE u (id i32, b boolean DEFAULT 0)", false],
    ["ALTER TABLE t ADD COLUMN c boolean DEFAULT 0", false],
    ["INSERT INTO t (id, b) VALUES (10, 0 + 0)", true],
    ["INSERT INTO t (id, b) SELECT 11, 0", true],
    ["UPDATE t SET b = 0 WHERE id = 1", true],
    ["INSERT INTO t (id, b) VALUES (1, true) ON CONFLICT (id) DO UPDATE SET b = 0", true],
    ["MERGE INTO t USING (SELECT 1 AS k) s ON t.id = s.k WHEN MATCHED THEN UPDATE SET b = 0", true],
  ];
  for (const env of [new Environment(), withCast]) {
    for (const [sql, storesWith] of stmts) {
      const s = createMemoryDatabase({ environment: env }).session();
      s.execute("CREATE TABLE t (id i32 PRIMARY KEY, b boolean)");
      s.execute("INSERT INTO t VALUES (1, true)");
      const want = env === withCast && storesWith ? "" : "42804";
      assert.equal(
        stateOf(() => queryOutcome(s, sql)),
        want,
        `${sql} (cast registered: ${env === withCast})`,
      );
    }
  }
});
