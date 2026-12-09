// A host function's call notation (builtin-registration.md §3.1 items 4–5; extensibility.md §4.2.7):
// what the corpus (types/host_call_notation_jed.test) cannot express — the registration's rejections,
// the values a kernel receives through a default or a variadic spread, and resolutions over function
// sets the layouts extension does not register. Mirrors impl/go/host_call_form_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  createMemoryDatabase,
  EngineError,
  Environment,
  type EnvironmentBuilder,
  type HostFunctionSpec,
  type HostKernel,
} from "../src/lib.ts";
import { jsonbIn } from "../src/json.ts";
import type { Session } from "../src/shared.ts";
import {
  arrayValue,
  boolValue,
  intValue,
  jsonbValue,
  nullValue,
  render,
  textValue,
  type Value,
} from "../src/value.ts";
import { queryOutcome } from "./util.ts";

// joinKernel renders its arguments joined by '|', NULL as "∅".
const joinKernel: HostKernel = (_ctx, args) =>
  textValue(args.map((a) => (a.kind === "null" ? "∅" : render(a))).join("|"));

function fn(
  name: string,
  argTypes: string[],
  result: string,
  extra: Partial<HostFunctionSpec> = {},
  kernel: HostKernel = joinKernel,
): HostFunctionSpec {
  return { name, argTypes, result, kernel, ...extra };
}

function errOf(f: () => unknown): EngineError {
  try {
    f();
  } catch (e) {
    if (e instanceof EngineError) return e;
    throw e;
  }
  throw new Error("expected an error");
}

function dbExt(b: EnvironmentBuilder, ...setup: string[]): Session {
  const s = createMemoryDatabase({ environment: b.build() }).session();
  for (const sql of setup) queryOutcome(s, sql);
  return s;
}

// oneVal is the single value sql returns with params bound, rendered.
function oneVal(s: Session, sql: string, ...params: Value[]): string {
  const o = queryOutcome(s, sql, params);
  if (o.kind !== "query" || o.rows.length !== 1) throw new Error(`expected one row for ${sql}`);
  return render(o.rows[0]![0]!);
}

function errAt(s: Session, sql: string, ...params: Value[]): EngineError {
  return errOf(() => queryOutcome(s, sql, params));
}

// Names, defaults and VARIADIC are checked at registration as PostgreSQL's CREATE FUNCTION checks
// them.
test("call notation registration errors", () => {
  const cases: [HostFunctionSpec, string, string][] = [
    [
      fn("f", ["i64", "i64"], "text", { paramNames: ["a"] }),
      "42P13",
      "1 parameter names for 2 parameters",
    ],
    [
      fn("f", ["i64", "i64"], "text", { paramNames: ["a", "a"] }),
      "42P13",
      'parameter name "a" used more than once',
    ],
    [
      fn("f", ["i64"], "text", { defaults: [intValue(1n), intValue(2n)] }),
      "42P13",
      "2 defaults for 1 parameters",
    ],
    [fn("f", ["i64"], "text", { defaults: [textValue("x")] }), "42804", "not a value of type i64"],
    [fn("f", ["i32"], "text", { defaults: [intValue(1n << 40n)] }), "22003", "out of range"],
    [
      fn("f", ["i64[]"], "text", { defaults: [intValue(1n)] }),
      "42804",
      "not a value of type i64[]",
    ],
    [
      fn("f", ["anyelement"], "text", { defaults: [intValue(1n)] }),
      "0A000",
      "parameter 1 of type anyelement",
    ],
    [fn("f", ["family:integer"], "text", { defaults: [intValue(1n)] }), "0A000", "family:integer"],
    [fn("f", ["i64"], "text", { variadic: true }), "42P13", "VARIADIC parameter must be an array"],
    [
      fn("f", ["i64[]", "i64"], "text", { variadic: true }),
      "42P13",
      "VARIADIC parameter must be an array",
    ],
    [
      fn("f", ["anyelement"], "text", { variadic: true }),
      "42P13",
      "VARIADIC parameter must be an array",
    ],
    [fn("f", [], "text", { variadic: true }), "42P13", "needs a parameter"],
  ];
  for (const [spec, code, message] of cases) {
    const e = errOf(() => Environment.builder().registerFunction(spec));
    assert.equal(e.code(), code, `${spec.name}${spec.argTypes}: ${e.message}`);
    assert.ok(e.message.includes(message), `${spec.name}${spec.argTypes}: ${e.message}`);
  }
  // What PostgreSQL accepts is accepted: unnamed parameters among named ones, a NULL default, an
  // array default, and a VARIADIC T[], anyarray, anycompatiblearray or array-of-range parameter.
  const b = Environment.builder();
  for (const spec of [
    fn("ok", ["i64", "text"], "text", { paramNames: ["", "b"], defaults: [nullValue()] }),
    fn("ok", ["i64[]"], "text", { variadic: true, defaults: [arrayValue([intValue(1n)])] }),
    fn("ok", ["text", "anyarray"], "text", { variadic: true }),
    fn("ok", ["anycompatiblearray"], "anycompatible", { variadic: true }),
    fn("ok", ["int4range[]"], "text", { variadic: true }),
  ]) {
    b.registerFunction(spec);
  }
  // VARIADIC is no part of a signature's identity, as in PostgreSQL: f(i64[]) is f(VARIADIC i64[]).
  assert.equal(errOf(() => b.registerFunction(fn("ok", ["i64[]"], "text"))).code(), "42723");
});

// Named and mixed notation place each argument at its parameter, the omitted ones taking their
// defaults; a name no candidate has, a parameter given twice, or a required one omitted leaves no
// candidate (42883), and a name repeated or a positional argument after a named one is 42601.
test("named arguments and defaults", () => {
  const b = Environment.builder();
  for (const spec of [
    fn("nf", ["i64", "text", "i64"], "text", {
      paramNames: ["a", "b", "c"],
      defaults: [textValue("x"), intValue(0n)],
    }),
    fn("pos", ["i64"], "text", { paramNames: ["x"] }),
    fn("pos", ["text"], "text", { paramNames: ["y"] }),
    fn("make_interval", ["text"], "text", { paramNames: ["label"] }),
    fn("amb", ["i64"], "text"),
    fn("amb", ["i64", "i64"], "text", { defaults: [intValue(7n)] }),
  ]) {
    b.registerFunction(spec);
  }
  const s = dbExt(b);
  for (const [sql, want] of [
    ["SELECT nf(1)", "1|x|0"],
    ["SELECT nf(1, 'y')", "1|y|0"],
    ["SELECT nf(1, 'y', 2)", "1|y|2"],
    ["SELECT nf(c => 5, a => 2)", "2|x|5"],
    ["SELECT nf(1, c => 3)", "1|x|3"],
    ["SELECT nf(b => 'q', a => CAST(4 AS i32))", "4|q|0"],
    ["SELECT pos(x => 1)", "1"],
    ["SELECT pos(y => 'a')", "a"],
    // A name a dedicated resolver owns: make_interval's resolver declines the name, and the host
    // function takes the call (extensibility.md §4.2 "A name a dedicated resolver owns").
    ["SELECT make_interval(label => 'x')", "x"],
    ["SELECT make_interval(days => 2)::text", "2 days"],
    ["SELECT amb(1, 2)", "1|2"],
  ]) {
    assert.equal(oneVal(s, sql!), want, sql);
  }
  for (const [sql, code, message] of [
    ["SELECT nf(b => 'q')", "42883", ""],
    ["SELECT nf(1, a => 2)", "42883", ""],
    ["SELECT nf(1, d => 2)", "42883", 'has no parameter named "d"'],
    ["SELECT nf(a => 1, a => 2)", "42601", "used more than once"],
    ["SELECT nf(a => 1, 2)", "42601", "positional argument cannot follow named argument"],
    ["SELECT nf()", "42883", ""],
    ["SELECT nf(1, 'y', 2, 3)", "42883", ""],
    // Both amb(i64) and amb(i64, i64 DEFAULT 7) take amb(1): ambiguous, as in PostgreSQL.
    ["SELECT amb(1)", "42725", ""],
    ["SELECT amb(CAST(1 AS i32))", "42725", ""],
    // amb has no parameter names.
    ["SELECT amb(a => 1)", "42883", 'has no parameter named "a"'],
  ]) {
    const e = errAt(s, sql!);
    assert.equal(e.code(), code, `${sql}: ${e.message}`);
    assert.ok(e.message.includes(message!), `${sql}: ${e.message}`);
  }
});

// A variadic parameter collects its trailing arguments into an array of the bound element type — the
// kernel sees them converted as arguments are — or, with the VARIADIC keyword, takes an array as it is.
test("variadic arguments", () => {
  let seen: string[] = [];
  const record: HostKernel = (ctx, args) => {
    const a = args[args.length - 1]!;
    seen = a.kind === "array" ? a.elements.map((e) => e.kind) : [];
    return joinKernel(ctx, args);
  };
  const b = Environment.builder();
  for (const spec of [
    // Immutable, so a call of constants folds: the folded constructor converts as the evaluated one.
    fn("vdec", ["decimal[]"], "text", { variadic: true, volatility: "immutable" }, record),
    fn("vf", ["f64[]"], "text", { variadic: true }, record),
    fn("vcat", ["text", "anyarray"], "text", { variadic: true }, record),
    fn("vpick", ["anycompatiblearray"], "anycompatiblearray", { variadic: true }, (_c, a) => a[0]!),
    // A function taking the arguments as declared masks a variadic one's spread (PostgreSQL).
    fn("vm", ["i64"], "text", {}, () => textValue("plain")),
    fn("vm", ["i64[]"], "text", { variadic: true }, () => textValue("variadic")),
    // A variadic parameter with a default takes a call that omits it.
    fn("vd", ["text", "i64[]"], "text", { variadic: true, defaults: [arrayValue([])] }),
  ]) {
    b.registerFunction(spec);
  }
  const s = dbExt(b);
  for (const [sql, want, kinds] of [
    ["SELECT vdec(1, CAST(2 AS i16), 2.5)", "{1,2,2.5}", ["decimal", "decimal", "decimal"]],
    ["SELECT vf(CAST(1 AS f32), 2.5)", "{1,2.5}", ["f64", "f64"]],
    ["SELECT vcat('-', 1, 2)", "-|{1,2}", ["int", "int"]],
    ["SELECT vcat('-', VARIADIC ARRAY['a', 'b'])", "-|{a,b}", ["text", "text"]],
    ["SELECT vdec(VARIADIC '{3,4}')", "{3,4}", ["decimal", "decimal"]],
  ] as [string, string, string[]][]) {
    assert.equal(oneVal(s, sql), want, sql);
    assert.deepEqual(seen, kinds, sql);
  }
  for (const [sql, want] of [
    ["SELECT vpick(1, 2.5)", "{1,2.5}"],
    ["SELECT vm(CAST(1 AS i32))", "plain"],
    ["SELECT vm(1, 2)", "variadic"],
    ["SELECT vm(VARIADIC ARRAY[1])", "variadic"],
    ["SELECT vd('a')", "a|{}"],
    ["SELECT vd('a', 1)", "a|{1}"],
  ]) {
    assert.equal(oneVal(s, sql!), want, sql);
  }
  for (const [sql, code] of [
    ["SELECT vdec()", "42883"],
    ["SELECT vdec(VARIADIC 5)", "42883"],
    ["SELECT vcat('-', 1, 'x'::text)", "42883"],
    ["SELECT vcat(VARIADIC ARRAY['a'])", "42883"],
    // Named notation does not reach a variadic function.
    ["SELECT vd(a => 'x')", "42883"],
    // The VARIADIC keyword reaches only a variadic function.
    ["SELECT vm(VARIADIC 1)", "42883"],
  ]) {
    assert.equal(errAt(s, sql!).code(), code, sql);
  }
});

// A bare string literal adapts to an array or range slot by the type's input, as PostgreSQL coerces
// an unknown literal (builtin-registration.md §3.1 item 5), and a bind parameter takes the slot's type.
test("literal into a container slot", () => {
  const b = Environment.builder();
  for (const spec of [
    fn("alen", ["text[]"], "i64", {}, (_c, a) => {
      const v = a[0]!;
      return intValue(BigInt(v.kind === "array" ? v.elements.length : 0));
    }),
    fn("rshow", ["int8range"], "text"),
    // The jsonpath query functions' shape: a jsonb constant default, a bare literal as a path.
    fn("jp", ["jsonb", "jsonpath", "jsonb", "boolean"], "text", {
      paramNames: ["target", "path", "vars", "silent"],
      defaults: [jsonbValue(jsonbIn("{}")), boolValue(false)],
    }),
  ]) {
    b.registerFunction(spec);
  }
  const s = dbExt(b);
  assert.equal(oneVal(s, "SELECT alen('{a,b,c}')"), "3");
  assert.equal(oneVal(s, "SELECT rshow('[1,5)')"), "[1,5)");
  assert.equal(oneVal(s, "SELECT alen($1)", arrayValue([textValue("x")])), "1");
  assert.equal(errAt(s, "SELECT alen('{a,b')").code(), "22P02");
  assert.equal(oneVal(s, `SELECT jp('{"a":1}', '$.a', silent => true)`), '{"a": 1}|$."a"|{}|true');
});

// The call node is the declared-order call: EXPLAIN prints a default as its constant and a spread as
// its ARRAY constructor; a defaulted or named call of a concrete function backs an index as the
// function does.
test("call notation node and index", () => {
  const b = Environment.builder();
  b.registerFunction(
    fn("dz", ["i64", "i64"], "text", {
      paramNames: ["a", "b"],
      defaults: [intValue(9n)],
      volatility: "immutable",
      componentId: "test/dz",
    }),
  );
  b.registerFunction(fn("vs", ["i64[]"], "text", { variadic: true }));
  const s = dbExt(
    b,
    "CREATE TABLE t (id i32 PRIMARY KEY, x i64)",
    "INSERT INTO t VALUES (1, 4), (2, 5)",
  );
  for (const [sql, explains] of [
    ["EXPLAIN (VERBOSE, COSTS FALSE) SELECT dz(x) FROM t", "dz(#1, 9)"],
    ["EXPLAIN (VERBOSE, COSTS FALSE) SELECT dz(b => 1, a => x) FROM t", "dz(#1, 1)"],
    ["EXPLAIN (VERBOSE, COSTS FALSE) SELECT vs(x, 2) FROM t", "vs(array[#1, 2])"],
  ]) {
    const o = queryOutcome(s, sql!);
    assert.equal(o.kind, "query", sql);
    if (o.kind !== "query") continue;
    const found = o.rows.some((r) =>
      r.some((v) => v.kind !== "null" && render(v).includes(explains!)),
    );
    assert.ok(
      found,
      `${sql}: EXPLAIN lacks ${explains}: ${JSON.stringify(o.rows.map((r) => r.map(render)))}`,
    );
  }
  queryOutcome(s, "CREATE INDEX t_dz ON t (dz(x))");
  assert.equal(oneVal(s, "SELECT id FROM t WHERE dz(x) = '5|9'"), "2");
  assert.equal(oneVal(s, "SELECT id FROM t WHERE dz(a => x) = '4|9'"), "1");
});
