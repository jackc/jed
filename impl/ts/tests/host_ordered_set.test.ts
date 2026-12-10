// Host ordered-set and hypothetical-set aggregates (builtin-registration.md §3.4 item 4,
// extensibility.md §4.2.11) on the surface the corpus cannot express (CLAUDE.md §7): registration
// errors, what the step and final functions see through the API, and a file whose ordered-set
// definition's kernel is missing. Behavior is the corpus's (query/host_ordered_set_jed.test,
// ddl/create_aggregate_ordered_set_jed.test and the resource query-memory files). Mirrors
// impl/go/host_ordered_set_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import { loadEngine, toImage } from "../src/format.ts";
import {
  createMemoryDatabase,
  EngineError,
  Environment,
  type HostAggregateSpec,
  type HostAggregateStep,
  type HostOrderedSetFinal,
  kernelType,
  type Session,
} from "../src/lib.ts";
import { Engine, execute } from "../src/tooling.ts";
import { arrayValue, intValue, render, textValue, type Value } from "../src/value.ts";
import { errCode } from "./util.ts";

const PAGE = 4096;

function codeOf(f: () => unknown): string {
  try {
    f();
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    throw e;
  }
  return "";
}

// joined renders a query's rows as "v|v; v|v".
function joined(s: Session, sql: string): string {
  const out: string[] = [];
  for (const r of s.query(sql)) out.push(r.map(render).join("|"));
  return out.join("; ");
}

// joinedEngine is joined over an engine.
function joinedEngine(db: Engine, sql: string): string {
  const out = execute(db, sql);
  if (out.kind !== "query") throw new Error(`expected a query result for ${sql}`);
  return out.rows.map((r) => r.map(render).join("|")).join("; ");
}

test("host ordered-set aggregate registration errors", () => {
  const step: HostAggregateStep = (_ctx, state) => state;
  const osFinal: HostOrderedSetFinal = (_ctx, state) => state;
  const osa = (
    name: string,
    direct: string[],
    aggregated: string[],
    extra: Partial<HostAggregateSpec> = {},
  ): HostAggregateSpec => ({
    name,
    orderedSet: true,
    directArgs: direct,
    args: aggregated,
    state: "i64",
    result: "i64",
    step,
    ...extra,
  });
  const plain = (extra: Partial<HostAggregateSpec>): HostAggregateSpec => ({
    name: "a",
    args: ["i64"],
    state: "i64",
    result: "i64",
    step,
    ...extra,
  });
  const cases: [string, HostAggregateSpec, string][] = [
    ["no aggregated argument", osa("a", ["i64"], [], { initial: intValue(0n) }), "22023"],
    ["a final", osa("a", [], ["i64"], { final: (_ctx, s) => s }), "22023"],
    [
      "moving implementation",
      osa("a", [], ["i64"], { movingState: "i64", movingStep: step, movingInverse: step }),
      "22023",
    ],
    ["orderedSetFinal on a plain aggregate", plain({ orderedSetFinal: osFinal }), "22023"],
    ["directArgs on a plain aggregate", plain({ directArgs: ["i64"] }), "22023"],
    ["lane step", osa("a", [], ["i64"], { step: undefined, laneStep: (_ctx, s) => s }), "22023"],
    [
      "strict, no initial, first aggregated argument not the state",
      osa("a", ["i64"], ["i32"]),
      "22023",
    ],
    ["hypothetical on a plain aggregate", plain({ hypothetical: true }), "42P13"],
    [
      "hypothetical, mismatched direct type",
      osa("a", ["text"], ["i64"], { hypothetical: true }),
      "42P13",
    ],
    [
      "hypothetical, too few direct arguments",
      osa("a", ["i64"], ["i64", "i64"], { initial: intValue(0n), hypothetical: true }),
      "42P13",
    ],
    ["built-in plain aggregate name", osa("sum", [], ["i64"]), "42723"],
    ["built-in hypothetical-set (window) name", osa("rank", ["i64"], ["i64"]), "42723"],
  ];
  for (const [what, spec, code] of cases) {
    assert.equal(
      codeOf(() => Environment.builder().registerAggregate(spec)),
      code,
      what,
    );
  }

  // What registers: no direct argument, a hypothetical one, a polymorphic one, one with an array
  // state, and one over a built-in ordered-set aggregate's name (the same kind, D10).
  for (const spec of [
    osa("plain_osa", [], ["i64"]),
    osa("hypo", ["text", "i64"], ["i64"], {
      initial: intValue(0n),
      hypothetical: true,
      orderedSetFinal: osFinal,
    }),
    osa("poly", ["i64"], ["anyelement"], { state: "anyelement", result: "anyelement" }),
    osa("arr", [], ["i64"], {
      state: "i64[]",
      initial: arrayValue([]),
      orderedSetFinal: osFinal,
    }),
    osa("mode", [], ["i64"]),
  ]) {
    assert.equal(
      codeOf(() => Environment.builder().registerAggregate(spec)),
      "",
      spec.name,
    );
  }

  // One kind per name between host aggregates, both ways.
  let b = Environment.builder();
  b.registerAggregate(osa("both", [], ["i64"]));
  assert.equal(
    codeOf(() =>
      b.registerAggregate({ name: "both", args: ["text"], state: "text", result: "text", step }),
    ),
    "42723",
    "plain over ordered-set",
  );
  assert.equal(
    codeOf(() => b.registerAggregate(osa("both", [], ["text"], { initial: intValue(0n) }))),
    "",
    "ordered-set overload",
  );
  b = Environment.builder();
  b.registerAggregate({ name: "both", args: ["text"], state: "text", result: "text", step });
  assert.equal(
    codeOf(() => b.registerAggregate(osa("both", [], ["i64"]))),
    "42723",
    "ordered-set over plain",
  );
});

// The step sees the aggregated arguments in the WITHIN GROUP order, ties in input order; the final
// sees the state and the direct arguments converted to their declared types, once per group; a
// strict final is not called for a NULL direct argument.
test("host ordered-set aggregate API", () => {
  let finals = 0;
  const trace: HostAggregateSpec = {
    name: "trace",
    orderedSet: true,
    directArgs: ["text", "i64"],
    args: ["i64", "text"],
    state: "text",
    result: "text",
    initial: textValue(""),
    step: (_ctx, state, args) => {
      if (args.length !== 2) {
        throw new EngineError("invalid_parameter_value", `step got ${args.length} arguments`);
      }
      let s = render(state);
      if (s !== "") s += ",";
      return textValue(s + render(args[0]!) + render(args[1]!));
    },
    orderedSetFinal: (_ctx, state, direct) => {
      finals++;
      const n = direct[1];
      if (direct.length !== 2 || n === undefined || n.kind !== "int") {
        throw new EngineError("invalid_parameter_value", "final got bad direct arguments");
      }
      return textValue(render(direct[0]!) + String(n.int) + ":" + render(state));
    },
  };
  const env = Environment.builder().registerAggregate(trace).build();
  const s = createMemoryDatabase({ environment: env }).session();
  s.execute("CREATE TABLE t (id i32 PRIMARY KEY, g i32, x i64, s text)");
  s.execute("INSERT INTO t VALUES (1, 1, 2, 'a'), (2, 1, 1, 'b'), (3, 1, 2, 'c'), (4, 2, 7, 'd')");
  assert.equal(
    joined(
      s,
      "SELECT g, trace('p', g) WITHIN GROUP (ORDER BY x DESC, s DESC) FROM t GROUP BY g ORDER BY g",
    ),
    "1|p1:2c,2a,1b; 2|p2:7d",
  );
  assert.equal(finals, 2, "the final runs once per group");
  assert.equal(
    joined(s, "SELECT trace('p', 0) WITHIN GROUP (ORDER BY x, id::text) FROM t"),
    "p0:12,21,23,74",
  );
  finals = 0;
  assert.equal(joined(s, "SELECT trace(NULL, 1) WITHIN GROUP (ORDER BY x, s) FROM t"), "NULL");
  assert.equal(finals, 0, "a NULL direct argument calls no strict final");
});

// A file opens without the kernel of an ordered-set definition's final function: a call is XX002
// when it runs, and the definition can be dropped.
test("an ordered-set definition's kernel missing on reopen", () => {
  const env = Environment.builder()
    .registerKernel({
      name: "jed.test/k.plus",
      args: [kernelType("i64"), kernelType("i64")],
      result: kernelType("i64"),
      kernel: (_ctx, args: Value[]) => {
        const a = args[0]!;
        const c = args[1]!;
        return intValue((a.kind === "int" ? a.int : 0n) + (c.kind === "int" ? c.int : 0n));
      },
      volatility: "immutable",
    })
    .build();
  const db = new Engine(env);
  db.pageSize = PAGE;
  execute(db, "CREATE FUNCTION add8(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_add'");
  execute(db, "CREATE FUNCTION plus(i64, i64) RETURNS i64 LANGUAGE internal AS 'jed.test/k.plus'");
  execute(
    db,
    "CREATE AGGREGATE o(i64 ORDER BY i64) (SFUNC = add8, STYPE = i64, FINALFUNC = plus, INITCOND = '0')",
  );
  execute(db, "CREATE TABLE t (id i32 PRIMARY KEY, n i64)");
  execute(db, "INSERT INTO t VALUES (1, 2), (2, 3)");
  assert.equal(joinedEngine(db, "SELECT o(10) WITHIN GROUP (ORDER BY n) FROM t"), "15");
  const e = loadEngine(toImage(db, PAGE, 1n), new Environment());
  assert.equal(
    errCode(() => execute(e, "SELECT o(10) WITHIN GROUP (ORDER BY n) FROM t")),
    "XX002",
  );
  assert.ok(joinedEngine(e, "SELECT arguments FROM jed_aggregates").includes("i64 ORDER BY i64"));
  execute(e, "DROP AGGREGATE o(i64 ORDER BY i64)");
  assert.equal(
    errCode(() => execute(e, "SELECT o(10) WITHIN GROUP (ORDER BY n) FROM t")),
    "42883",
  );
});
