// Host casts between two built-in types (spec/design/layout-classes.md §13.9, host-types.md §5.2):
// what the corpus (types/host_builtin_cast_jed.test) cannot express — the registration errors and
// their order, a built-in statement unchanged by registering such casts, and the persisted index
// dependency across a reopen, the same for an element-wise array cast through a registered cast's
// function, the probe rewind invariant, and the json types at a host signature's other sites. Mirrors
// impl/go/host_builtin_cast_test.go.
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
import type { Expr, Select } from "../src/ast.ts";
import { scalarColType } from "../src/catalog.ts";
import { type AggCtx, Engine, type SelectPlan } from "../src/executor.ts";
import { mergeTimezoneDeps } from "../src/index_dependencies.ts";
import { jsonbIn } from "../src/json.ts";
import { parseSQL } from "../src/parser.ts";
import { Planning, paramIsNull, paramValue } from "../src/plan_params.ts";
import { castOperandTypeOf, markProbe, rewindProbe, setCastOperandType } from "../src/resolve.ts";
import { ParamTypes, resolvedTypeOf } from "../src/scope.ts";
import { execute } from "../src/tooling.ts";
import {
  boolValue,
  decimalValue,
  intValue,
  jsonPathValue,
  jsonValue,
  jsonbValue,
  render,
} from "../src/value.ts";
import { queryOutcome } from "./util.ts";

const scratch = mkdtempSync(join(tmpdir(), "jed-host-builtin-cast-"));
after(() => rmSync(scratch, { recursive: true, force: true }));

// boolToDecimal is boolean → decimal (true 1, false 0), as the layouts extension's bool_to_decimal.
function boolToDecimal(componentId: string, semanticVersion: number): HostFunctionSpec {
  return {
    name: "bool_to_decimal",
    argTypes: ["bool"],
    result: "decimal",
    kernel: (_ctx, a) => {
      const v = a[0]!;
      return decimalValue(Decimal.fromBigInt(v.kind === "bool" && v.value ? 1n : 0n));
    },
    volatility: "immutable",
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
    kernel: (_ctx, a) => {
      const v = a[0]!;
      return boolValue(v.kind === "int" && v.int !== 0n);
    },
    volatility: "immutable",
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
  const ident = (_ctx: unknown, a: Value[]): Value => a[0]!;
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
      kernel: (_ctx, a) => {
        const v = a[0]!;
        return boolValue(v.kind === "int" && v.int !== 0n);
      },
      volatility: "immutable",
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

// An element-wise array cast through a registered cast's function calls the function on every
// element, so a persisted index expression or CHECK holding one records the function as a dependency,
// as a call does (host-types.md §5.2), the scalar form's index test over boolean[] → decimal[]. On
// reopen with the same registration the index and the check are used and maintained; with the
// function at another version a write is refused (XX002); with the cast no longer registered the
// expression no longer resolves, so a write that needs it is refused with the array cast's 42804, while
// a read that does not name it works.
for (const [name, ddl] of [
  ["index", "CREATE INDEX t_bd ON t ((ba::decimal[]))"],
  ["check", "ALTER TABLE t ADD CONSTRAINT first_true CHECK ((ba::decimal[])[1] = 1)"],
] as const) {
  test(`an element-wise cast between built-in types is a dependency (${name})`, () => {
    const path = join(scratch, `builtin_cast_array_${name}.jed`);
    let db = createDatabase(path, { skipFsync: true, environment: builtinCastEnv(true, 1) });
    db.execute("CREATE TABLE t (id i64 PRIMARY KEY, ba boolean[])");
    db.execute("INSERT INTO t VALUES (1, '{t,f}'), (2, '{t}')");
    db.execute(ddl);
    db.close();

    db = openDatabase(path, { skipFsync: true, environment: builtinCastEnv(true, 1) });
    db.execute("INSERT INTO t VALUES (3, '{t,t}')");
    assert.deepEqual(ids(db, "SELECT id FROM t WHERE ba::decimal[] = '{1,1}'"), [3n]);
    db.close();

    // The dependency is the function's identity: another version makes the index or the check stale.
    db = openDatabase(path, { skipFsync: true, environment: builtinCastEnv(true, 2) });
    assert.equal(
      stateOf(() => db.execute("INSERT INTO t VALUES (4, '{t}')")),
      "XX002",
    );
    assert.deepEqual(ids(db, "SELECT id FROM t ORDER BY id"), [1n, 2n, 3n]);
    db.close();

    // The function still registered but not the cast, and then no extension at all.
    for (const env of [builtinCastEnv(false, 1), new Environment()]) {
      db = openDatabase(path, { skipFsync: true, environment: env });
      assert.deepEqual(ids(db, "SELECT id FROM t ORDER BY id"), [1n, 2n, 3n]);
      assert.equal(
        stateOf(() => db.execute("INSERT INTO t VALUES (4, '{t}')")),
        "42804",
      );
      db.close();
    }
  });
}

// The admission rules a call meets apply to an element-wise array cast's function (host-types.md
// §5.2): an index expression needs it IMMUTABLE (42P17), a CHECK or an index needs its component
// identity (42P17), and a stored generated column refuses it as it refuses a host call (0A000).
test("an element-wise cast's function meets a call's admission rules", () => {
  const env = (spec: Partial<HostFunctionSpec>): Environment =>
    Environment.builder()
      .registerFunction({
        ...boolToDecimal("", 1),
        componentId: undefined,
        semanticVersion: undefined,
        volatility: undefined,
        ...spec,
      })
      .registerCast({
        source: "boolean",
        target: "decimal",
        function: "bool_to_decimal",
        context: "explicit",
      })
      .build();
  const volatileEnv = env({ componentId: "test/bool_to_decimal" });
  const unversioned = env({ volatility: "immutable" });
  const setup = "CREATE TABLE t (id i64 PRIMARY KEY, b boolean, ba boolean[])";
  const session = (e: Environment) => {
    const s = createMemoryDatabase({ environment: e }).session();
    s.execute(setup);
    return s;
  };

  let s = session(volatileEnv);
  assert.equal(
    stateOf(() => s.execute("CREATE INDEX t_bd ON t ((ba::decimal[]))")),
    "42P17",
  );
  // The scalar form, for comparison.
  assert.equal(
    stateOf(() => s.execute("CREATE INDEX t_bd ON t ((b::decimal))")),
    "42P17",
  );
  // A CHECK has no volatility gate: a versioned VOLATILE function is admitted.
  s.execute("ALTER TABLE t ADD CONSTRAINT c CHECK ((ba::decimal[])[1] = 1)");

  s = session(unversioned);
  assert.equal(
    stateOf(() => s.execute("CREATE INDEX t_bd ON t ((ba::decimal[]))")),
    "42P17",
  );
  assert.equal(
    stateOf(() => s.execute("ALTER TABLE t ADD CONSTRAINT c CHECK ((ba::decimal[])[1] = 1)")),
    "42P17",
  );

  s = session(builtinCastEnv(true, 1));
  assert.equal(
    stateOf(() =>
      s.execute("ALTER TABLE t ADD COLUMN g decimal[] GENERATED ALWAYS AS (ba::decimal[]) STORED"),
    ),
    "0A000",
  );
  assert.equal(
    stateOf(() =>
      s.execute("ALTER TABLE t ADD COLUMN g decimal GENERATED ALWAYS AS (b::decimal) STORED"),
    ),
    "0A000",
  );
});

type PlannerInternals = {
  planSelect(select: Select, parent: null, ctes: [], ptypes: ParamTypes): SelectPlan;
};

// An uncorrelated subquery whose body casts through a registered cast's function — element by
// element or as the scalar cast — is attempt-safe exactly when that function is not volatile
// (cost.md §6.1, builtin-registration.md §3.3 item 4): a volatile function's effect could not be
// taken back by a discarded columnar attempt; a non-volatile one's is only wasted work.
test("a registered cast's function makes a subquery attempt-unsafe only when volatile", () => {
  const volatileEnv = Environment.builder()
    .registerFunction({
      name: "bool_to_decimal",
      argTypes: ["bool"],
      result: "decimal",
      kernel: () => decimalValue(Decimal.fromBigInt(0n)),
    })
    .registerCast({
      source: "boolean",
      target: "decimal",
      function: "bool_to_decimal",
      context: "explicit",
    })
    .build();
  for (const [env, volatile] of [
    [builtinCastEnv(true, 1), false],
    [volatileEnv, true],
  ] as const) {
    const db = new Engine(env);
    execute(db, "CREATE TABLE t (id i64 PRIMARY KEY, b boolean, ba boolean[])");
    execute(db, "INSERT INTO t VALUES (1, true, '{t,f}')");
    for (const [sql, safe] of [
      ["SELECT (SELECT ba FROM t WHERE id = 1)", true],
      ["SELECT (SELECT b::decimal FROM t WHERE id = 1)", !volatile],
      ["SELECT (SELECT ba::decimal[] FROM t WHERE id = 1)", !volatile],
      ["SELECT (SELECT ba::text[] FROM t WHERE id = 1)", true],
    ] as const) {
      const parsed = parseSQL(sql);
      assert.equal(parsed.kind, "select");
      const plan = (db as unknown as PlannerInternals).planSelect(
        parsed as Select,
        null,
        [],
        new ParamTypes(),
      );
      const sub = plan.projections.find((p) => p.kind === "subquery");
      assert.ok(
        sub !== undefined && sub.kind === "subquery",
        `${sql}: no subquery node in the plan`,
      );
      assert.equal(sub.attemptSafe, safe, `${sql} (volatile ${volatile}): attemptSafe`);
    }
  }
});

// The probe invariant (markProbe): a probe that does not apply leaves the resolution state exactly as
// it found it — every field resolution writes, including the arrays it writes in place, the CAST
// operand types and the planning frame's observations — and a mark rewound twice restores the same
// state both times.
test("a probe's rewind restores the resolution state", () => {
  const planning = Planning.begin();
  try {
    const p = new ParamTypes();
    p.noteCol(0, scalarColType("i32"));
    const outer: Expr = { kind: "literal", literal: { kind: "null" } };
    const inner: Expr = { kind: "literal", literal: { kind: "null" } };
    setCastOperandType(p, outer, resolvedTypeOf("i32"));
    p.timezoneDeps = { dynamic: false, zones: [{ name: "b", version: "1", checksum: 0 }] };
    const ag: AggCtx = { collecting: false, groupKeys: [], specs: [] };
    const snap = () => ({
      types: p.types.map((t) => (t === null ? null : { ...t })),
      outer: castOperandTypeOf(outer),
      inner: castOperandTypeOf(inner),
      flags: [p.uncacheable, p.nonimmutable, p.attemptUnsafe, p.lastSubqueryAttemptSafe],
      zones: { dynamic: p.timezoneDeps.dynamic, zones: [...p.timezoneDeps.zones] },
      frameTypes: planning.probeTypes(),
      frameFacts: planning.probeFacts(),
      specs: ag.specs.length,
    });
    const before = snap();
    const m = markProbe(ag, p);
    for (let round = 1; round <= 2; round++) {
      // What a probe's resolution may write: a widened and a new parameter type (in place), the
      // enclosing CAST's operand type and a nested one's, the plan flags, a zone dependency (sorted
      // in place) and the frame's observations.
      p.noteCol(0, scalarColType("i64"));
      p.noteCol(2, scalarColType("i64"));
      setCastOperandType(p, outer, resolvedTypeOf("i64"));
      setCastOperandType(p, inner, resolvedTypeOf("i64"));
      p.uncacheable = p.nonimmutable = p.attemptUnsafe = p.lastSubqueryAttemptSafe = true;
      mergeTimezoneDeps(p.timezoneDeps, {
        dynamic: true,
        zones: [{ name: "a", version: "1", checksum: 0 }],
      });
      paramValue(0);
      paramIsNull(0);
      ag.specs.push({} as AggCtx["specs"][number]);
      rewindProbe(ag, p, m);
      assert.deepEqual(snap(), before, `rewind ${round}`);
    }
  } finally {
    planning.end();
  }
});

// json, jsonb and jsonpath are preloaded types, so a host function may return one and a host operator
// or aggregate may take one (host-types.md §2.2): the corpus's layouts functions
// (types/host_json_args_jed.test) take them as arguments; here the other sites.
test("a host function, operator or aggregate over the json types", () => {
  const b = Environment.builder();
  const fns: HostFunctionSpec[] = [
    {
      name: "mk_jsonb",
      argTypes: ["i64"],
      result: "jsonb",
      kernel: () => jsonbValue(jsonbIn('{"a": 1, "b": [1, 2]}')),
    },
    { name: "mk_json", argTypes: ["i64"], result: "json", kernel: () => jsonValue('{"a":  1}') },
    {
      name: "mk_path",
      argTypes: ["i64"],
      result: "jsonpath",
      kernel: () => jsonPathValue('$."a"'),
    },
    {
      name: "jb_plus",
      argTypes: ["jsonb", "i64"],
      result: "i64",
      kernel: (_ctx, a) => {
        const j = a[0]!;
        const n = a[1]!;
        const len = j.kind === "jsonb" && j.node.kind === "array" ? j.node.elements.length : 0;
        return intValue(BigInt(len) + (n.kind === "int" ? n.int : 0n));
      },
    },
  ];
  for (const f of fns) b.registerFunction({ ...f, volatility: "immutable" });
  b.registerOperator({ symbol: "+", function: "jb_plus", left: "jsonb", right: "i64" });
  b.registerAggregate({
    name: "jb_count",
    args: ["jsonb"],
    state: "i64",
    result: "i64",
    step: (_ctx, st) => intValue((st.kind === "int" ? st.int : 0n) + 1n),
    initial: intValue(0n),
  });
  const s = createMemoryDatabase({ environment: b.build() }).session();
  s.execute("CREATE TABLE j (id i64 PRIMARY KEY, b jsonb, a json)");
  s.execute("INSERT INTO j VALUES (1, '[1, 2]', '[3]'), (2, '{}', NULL)");
  const rows = (sql: string): string => {
    const o = queryOutcome(s, sql);
    assert.equal(o.kind, "query", sql);
    return o.kind === "query"
      ? o.rows
          .map((r) => r.map((v) => (v.kind === "null" ? "NULL" : render(v))).join("|"))
          .join("; ")
      : "";
  };
  for (const [sql, want] of [
    ["SELECT mk_jsonb(1) -> 'b', jsonb_typeof(mk_jsonb(1))", "[1, 2]|object"],
    ["SELECT mk_json(1), mk_json(1) -> 'a'", '{"a":  1}|1'],
    [`SELECT jsonb_path_query_first('{"a": 2}', mk_path(1))`, "2"],
    ["SELECT b + 1 FROM j ORDER BY id", "3; 1"],
    ["SELECT '[7]' + 1, '[7]'::jsonb + 2", "2|3"],
    ["SELECT jb_count(b), jb_count(a::jsonb), jb_count('[1]') FROM j", "2|1|2"],
  ] as const) {
    assert.equal(rows(sql), want, sql);
  }
  s.execute("INSERT INTO j SELECT 3, mk_jsonb(1), mk_json(1)");
  assert.equal(rows("SELECT b, a FROM j WHERE id = 3"), '{"a": 1, "b": [1, 2]}|{"a":  1}');
});
