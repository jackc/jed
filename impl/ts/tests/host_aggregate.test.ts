// Host aggregates (spec/design/extensibility.md §4.2.3, layout-classes.md §13.6 step 6b) — the host
// seams the corpus cannot see: the registration errors, the recorded flags, that a lane step folds as
// a row step does (rows, cost and errors), and that a grouped host aggregate spilling under a tiny
// work_mem gives the rows and cost it gives resident. Mirrors impl/go/host_aggregate_test.go.

import assert from "node:assert/strict";
import { mkdtempSync, readdirSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import {
  createDatabase,
  createMemoryDatabase,
  EngineError,
  type Environment,
  EnvironmentBuilder,
  type HostAggregateSpec,
  type HostContext,
  type HostKernel,
  HostLaneError,
} from "../src/lib.ts";
import { toImage } from "../src/format.ts";
import type { Session } from "../src/shared.ts";
import { Engine, execute, loadEngine } from "../src/tooling.ts";
import { intValue, nullValue, render, textValue, type Value } from "../src/value.ts";
import { queryOutcome } from "./util.ts";

function codeOf(fn: () => unknown): string | null {
  try {
    fn();
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    throw e;
  }
  return null;
}

function show(v: Value): string {
  return v.kind === "null" ? "NULL" : render(v);
}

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

function intOf(v: Value): bigint {
  return v.kind === "int" ? v.int : 0n;
}

// sumSqRow is a host aggregate summing squares of i64, stepping one row at a time.
function sumSqRow(name: string): HostAggregateSpec {
  return {
    name,
    args: ["i64"],
    state: "i64",
    result: "i64",
    initial: intValue(0n),
    step: (_ctx, state, args) => {
      const x = intOf(args[0]!);
      if (x === 9999n) throw new EngineError("invalid_parameter_value", "step refuses 9999");
      return intValue(intOf(state) + x * x);
    },
  };
}

// sumSqLane is sumSqRow with a lane step: the engine hands it one-row lanes.
function sumSqLane(name: string): HostAggregateSpec {
  return {
    name,
    args: ["i64"],
    state: "i64",
    result: "i64",
    initial: intValue(0n),
    laneStep: (_ctx, state, args) => {
      const lane = args[0] as BigInt64Array;
      if (lane.length !== 1) throw new Error(`lane of ${lane.length} rows`);
      const x = lane[0]!;
      if (x === 9999n) {
        throw new HostLaneError(0, new EngineError("invalid_parameter_value", "step refuses 9999"));
      }
      return intValue(intOf(state) + x * x);
    },
  };
}

function aggEnv(...aggs: HostAggregateSpec[]): Environment {
  const b = new EnvironmentBuilder();
  for (const a of aggs) b.registerAggregate(a);
  return b.build();
}

test("host aggregate registration errors", () => {
  const step = (_ctx: HostContext, state: Value): Value => state;
  const laneStep = (_ctx: HostContext, state: Value): Value => state;
  const final = (_ctx: HostContext, state: Value): Value => state;
  const base = { args: ["i64"], state: "i64", result: "i64", step };
  const cases: [string, HostAggregateSpec, string][] = [
    ["unknown arg type", { ...base, name: "a", args: ["nope"] }, "42704"],
    ["unknown state type", { ...base, name: "a", state: "nope" }, "42704"],
    ["unknown result type", { ...base, name: "a", result: "nope", final }, "42704"],
    ["negative cost", { ...base, name: "a", cost: -1n }, "22023"],
    ["no args, strict, no initial", { ...base, name: "a", args: [] }, "22023"],
    [
      "unknown volatility",
      { ...base, name: "a", volatility: "sometimes" as unknown as "stable" },
      "22023",
    ],
    [
      "polymorphic result, no polymorphic argument",
      { ...base, name: "a", result: "anyelement", final },
      "42P13",
    ],
    [
      "polymorphic state, no polymorphic argument",
      { ...base, name: "a", state: "anyarray", final },
      "42P13",
    ],
    [
      "moving without an inverse",
      { ...base, name: "a", movingState: "i64", movingStep: step },
      "22023",
    ],
    [
      "unknown moving state type",
      { ...base, name: "a", movingState: "nope", movingStep: step, movingInverse: step },
      "42704",
    ],
    [
      "moving state is not result, no moving final",
      {
        ...base,
        name: "a",
        movingState: "text",
        movingStep: step,
        movingInverse: step,
        movingInitial: textValue(""),
      },
      "22023",
    ],
    [
      "moving, strict, no moving initial, first arg is not the moving state",
      {
        ...base,
        name: "a",
        movingState: "i32",
        movingStep: step,
        movingInverse: step,
        movingFinal: final,
      },
      "22023",
    ],
    [
      "NULL moving initial",
      {
        ...base,
        name: "a",
        movingState: "i64",
        movingStep: step,
        movingInverse: step,
        movingInitial: nullValue(),
      },
      "22023",
    ],
    [
      "moving initial of another type",
      {
        ...base,
        name: "a",
        movingState: "i64",
        movingStep: step,
        movingInverse: step,
        movingInitial: textValue("x"),
      },
      "22023",
    ],
    ["no step", { name: "a", args: ["i64"], state: "i64", result: "i64" }, "22023"],
    ["both steps", { ...base, name: "a", laneStep }, "22023"],
    [
      "lane step without lane form",
      { name: "a", args: ["interval"], state: "interval", result: "interval", laneStep },
      "22023",
    ],
    ["no final, state is not result", { ...base, name: "a", result: "text" }, "22023"],
    ["no initial, first arg is not state", { ...base, name: "a", args: ["i32"] }, "22023"],
    ["NULL initial", { ...base, name: "a", initial: nullValue() }, "22023"],
    ["initial of another type", { ...base, name: "a", initial: textValue("x") }, "22023"],
    ["built-in scalar name", { ...base, name: "abs" }, "42723"],
    ["hand-resolved built-in name", { ...base, name: "timezone" }, "42723"],
    ["window function name", { ...base, name: "row_number" }, "42723"],
    ["ordered-set name", { ...base, name: "percentile_cont" }, "42723"],
    ["set-returning name", { ...base, name: "generate_series" }, "42723"],
    ["grouping", { ...base, name: "grouping" }, "42723"],
  ];
  for (const [what, spec, code] of cases) {
    assert.equal(
      codeOf(() => new EnvironmentBuilder().registerAggregate(spec)),
      code,
      what,
    );
  }

  // The extras that register: name(*) with an initial state, a non-strict aggregate without one
  // (its state starts NULL), a polymorphic one and a moving one.
  for (const a of [
    { ...base, name: "star", args: [], initial: intValue(0n) },
    { ...base, name: "loose", args: ["i32"], strict: false },
    {
      ...base,
      name: "poly",
      args: ["anycompatible"],
      state: "anycompatiblearray",
      result: "anycompatiblearray",
      strict: false,
    },
    {
      ...base,
      name: "mov",
      movingState: "i64",
      movingStep: step,
      movingInverse: step,
      keepsInputs: true,
      volatility: "stable" as const,
    },
  ] as HostAggregateSpec[]) {
    new EnvironmentBuilder().registerAggregate(a);
  }

  // A built-in plain aggregate's name is overloadable.
  new EnvironmentBuilder().registerAggregate({
    name: "sum",
    args: ["text"],
    state: "text",
    result: "text",
    step,
  });

  // Duplicate signature; a distinct signature overloads.
  const b = new EnvironmentBuilder();
  b.registerAggregate({ ...base, name: "agg" });
  assert.equal(
    codeOf(() => b.registerAggregate({ ...base, name: "agg" })),
    "42723",
  );
  b.registerAggregate({ name: "agg", args: ["text"], state: "text", result: "text", step });

  // A scalar and an aggregate taking the same argument count conflict in both orders.
  const fn = {
    name: "both",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx: HostContext, a: Value[]) => a[0]!,
  };
  const textAgg = { name: "both", args: ["text"], state: "text", result: "text", step };
  const b1 = new EnvironmentBuilder().registerFunction(fn);
  assert.equal(
    codeOf(() => b1.registerAggregate(textAgg)),
    "42723",
  );
  const b2 = new EnvironmentBuilder().registerAggregate(textAgg);
  assert.equal(
    codeOf(() => b2.registerFunction(fn)),
    "42723",
  );
});

// A file created before the host added scalar overloads already has a binary aggregate.
// It cannot redirect the preloaded scalar's defaulted and variadic calls.
test("host scalar and aggregate overloads on reopen", () => {
  const base = aggEnv(sumSqRow("mix"), {
    name: "mix",
    args: [],
    result: "i64",
    engineKernel: "star_count",
  });
  const db = new Engine(base);
  execute(db, "CREATE AGGREGATE mix(text, text) (KERNEL = 'text_string_agg')");
  const b = base.toBuilder();
  const joinKernel: HostKernel = (_ctx, args) => textValue(args.map(show).join("|"));
  b.registerFunction({
    name: "mix",
    argTypes: ["text", "text", "text"],
    result: "text",
    paramNames: ["x", "y", "z"],
    defaults: [textValue("z")],
    kernel: joinKernel,
  });
  b.registerFunction({
    name: "mix",
    argTypes: ["i64", "i64[]"],
    result: "text",
    variadic: true,
    kernel: joinKernel,
  });
  const e = loadEngine(toImage(db, 4096, 1n), b.build());
  for (const [sql, want] of [
    ["SELECT mix('a'::text, 'b'::text), mix(2), mix(*)", ["a|b|z", "4", "1"]],
    ["SELECT mix(y => 'b', x => 'a'), mix(1, 2, 3, 4)", ["a|b|z", "1|{2,3,4}"]],
  ] as const) {
    const result = execute(e, sql);
    assert.equal(result.kind, "query");
    assert.deepEqual(
      result.rows.map((row) => row.map(show)),
      [want],
      sql,
    );
  }
  for (const sql of [
    "SELECT mix(VARIADIC 2)",
    "SELECT mix(VARIADIC 2) OVER ()",
    "SELECT mix(x => 2) OVER ()",
  ]) {
    assert.equal(
      codeOf(() => execute(e, sql)),
      "42883",
      sql,
    );
  }
});

test("host aggregate flags are recorded", () => {
  const step = (_ctx: HostContext, state: Value): Value => state;
  const env = aggEnv(
    { name: "plain_agg", args: ["i64"], state: "i64", result: "i64", step },
    {
      name: "ordered_agg",
      args: ["i64"],
      state: "i64",
      result: "i64",
      step,
      orderDependent: true,
      cost: 7n,
      componentId: "com.example/ordered_agg",
    },
  );
  const got: Record<string, boolean> = {};
  for (const a of env.hostFunctions()!.aggregates) {
    got[a.name] = a.orderDependent;
    if (a.name === "ordered_agg") {
      assert.equal(a.cost, 7n);
      assert.equal(a.componentId, "com.example/ordered_agg");
    }
  }
  assert.deepEqual(got, { plain_agg: false, ordered_agg: true });
  // The flags survive a derived builder.
  const again = env.toBuilder().build();
  assert.deepEqual(
    again.hostFunctions()!.aggregates.map((a) => [a.name, a.orderDependent, a.cost]),
    [
      ["plain_agg", false, 1n],
      ["ordered_agg", true, 7n],
    ],
  );
});

test("a lane step folds as the row step does", () => {
  const s = createMemoryDatabase({
    environment: aggEnv(sumSqRow("sq_row"), sumSqLane("sq_lane")),
  }).session();
  s.execute("CREATE TABLE t (id i64 PRIMARY KEY, g i64, a i64)");
  s.execute(
    "INSERT INTO t SELECT x, x % 7, CASE WHEN x % 10 = 0 THEN NULL ELSE x % 50 END FROM generate_series(1, 2500) AS x",
  );
  const queries = [
    "SELECT %s(a) FROM t",
    "SELECT g, %s(a) FROM t GROUP BY g ORDER BY g",
    "SELECT g, %s(DISTINCT a) FILTER (WHERE id % 3 = 0) FROM t GROUP BY ROLLUP (g) ORDER BY g",
    "SELECT id, %s(a) OVER (ORDER BY id ROWS BETWEEN 2 PRECEDING AND CURRENT ROW) FROM t WHERE id < 200 ORDER BY id",
    "SELECT %s(a) FROM t WHERE id > 5000",
    // The step refuses 9999 at the second row: the same error either way.
    "SELECT %s(x) FROM (VALUES (1::i64), (9999::i64)) AS v(x)",
  ];
  for (const q of queries) {
    const row = batchRun(s, q.replace("%s", "sq_row"));
    const lane = batchRun(s, q.replace("%s", "sq_lane"));
    assert.equal(lane, row, q);
    assert.equal(q.includes("9999"), row.startsWith("error 22023"), `${q}: ${row}`);
  }
});

// Mirrors the blocking-spill invariant: a grouped host aggregate, with and without a state that
// starts NULL, gives the same rows and cost when its group table spills under a tiny work_mem.
test("a spilled host aggregate matches the resident one", () => {
  const joinAgg: HostAggregateSpec = {
    name: "join_agg",
    args: ["i64"],
    state: "text",
    result: "text",
    initial: textValue(""),
    step: (_ctx, state, args) => {
      const x = intOf(args[0]!);
      if (x < 0n) return nullValue();
      return textValue(`${(state as { text: string }).text},${x}`);
    },
    final: (_ctx, state) => textValue(`[${(state as { text: string }).text}]`),
    orderDependent: true,
  };
  const firstAgg: HostAggregateSpec = {
    name: "first_sum",
    args: ["i64"],
    state: "i64",
    result: "i64",
    step: (_ctx, state, args) => {
      const x = intOf(args[0]!);
      if (x < 0n) return nullValue();
      return intValue(intOf(state) + x);
    },
  };
  const dir = mkdtempSync(join(tmpdir(), "jed-host-agg-test-"));
  const database = createDatabase(join(dir, "host_agg.jed"), {
    skipFsync: true,
    environment: aggEnv(joinAgg, firstAgg, sumSqRow("sq_row")),
  });
  const db = database.session();
  try {
    db.execute("CREATE TABLE a (id i32 PRIMARY KEY, k i32, v i64)");
    for (let i = 0; i < 120; i++) {
      const k = i % 13 === 0 ? "NULL" : String(i % 17);
      const v = i % 11 === 0 ? "NULL" : i === 50 || i === 77 ? "-1" : String(i);
      db.execute(`INSERT INTO a VALUES (${i},${k},${v})`);
    }
    const queries = [
      "SELECT k, first_sum(v), sq_row(v), join_agg(v ORDER BY id) FROM a GROUP BY k",
      "SELECT k, first_sum(v), count(*) FROM a GROUP BY GROUPING SETS ((k),()) HAVING count(*)>0",
      "SELECT k, first_sum(DISTINCT v) FROM a GROUP BY k ORDER BY k",
      "SELECT first_sum(v), join_agg(v ORDER BY v DESC) FROM a",
    ];
    for (const q of queries) {
      db.setWorkMem(0);
      const want = batchRun(db, q);
      assert.ok(want.startsWith("rows "), `${q}: ${want}`);
      for (const budget of [1 << 20, 128]) {
        db.setWorkMem(budget);
        assert.equal(batchRun(db, q), want, `${q} at work_mem ${budget}`);
        assert.equal(
          readdirSync(dir).filter((name) => name.startsWith("jed-spill-")).length,
          0,
          `${q}: scratch left behind`,
        );
      }
    }
  } finally {
    db.close();
    database.close();
    rmSync(dir, { recursive: true, force: true });
  }
});
