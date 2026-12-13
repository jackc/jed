// Host functions with family, polymorphic and container signatures (builtin-registration.md §3.1
// items 1–2; extensibility.md §4.2.6): what the corpus (types/host_signature_jed.test) cannot express —
// the registration's rejections, the values a kernel receives, the checked result, and the candidate
// tie rule. Mirrors impl/go/host_signature_test.go.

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
import type { HostLaneKernel } from "../src/host_lane.ts";
import type { Session } from "../src/shared.ts";
import { arrayValue, intValue, nullValue, render, textValue, type Value } from "../src/value.ts";
import { queryOutcome } from "./util.ts";

const identity: HostKernel = (_ctx, args) => args[0]!;

function fn(name: string, argTypes: string[], result: string, kernel = identity): HostFunctionSpec {
  return { name, argTypes, result, kernel };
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

function dbExt(b: EnvironmentBuilder): Session {
  return createMemoryDatabase({ environment: b.build() }).session();
}

// oneVal is the single value sql returns with params bound, rendered.
function oneVal(s: Session, sql: string, ...params: Value[]): string {
  const o = queryOutcome(s, sql, params);
  if (o.kind !== "query" || o.rows.length !== 1) throw new Error(`expected one row for ${sql}`);
  return render(o.rows[0]![0]!);
}

function errCode(s: Session, sql: string, ...params: Value[]): string {
  return errOf(() => queryOutcome(s, sql, params)).code();
}

test("operator registration binds the function's fixed array slots", () => {
  const b = Environment.builder();
  b.registerFunction(fn("arr", ["i32[]"], "i32[]"));
  b.registerFunction(fn("arr", ["text[]"], "text[]"));
  const prefix = (right: string) =>
    b.registerOperator({ symbol: "%%", function: "arr", right, prefix: true });
  prefix("integer[][]");
  prefix("text[]");
  assert.equal(errOf(() => prefix("i32[]")).code(), "42723");
  assert.equal(errOf(() => prefix("i64[]")).code(), "42883");
  assert.equal(errOf(() => prefix("absent[]")).code(), "42704");
  b.registerFunction(fn("poly", ["anyarray"], "anyarray"));
  b.registerFunction(fn("derived", ["text[]"], "same_as_input"));
  for (const name of ["poly", "derived"]) {
    assert.equal(
      errOf(() =>
        b.registerOperator({ symbol: "!!", function: name, right: "text[]", prefix: true }),
      ).code(),
      "42883",
    );
  }
  // PostgreSQL's unknown operand rule picks the same-type pair before a
  // bare string would resolve to text. Both sides may be arrays.
  for (const right of ["text", "text[]"]) {
    b.registerFunction(fn("pick_right", ["text[]", right], right, (_ctx, args) => args[1]!));
    b.registerOperator({ symbol: "##", function: "pick_right", left: "text[]", right });
  }
  const s = dbExt(b);
  assert.equal(oneVal(s, "SELECT %% ARRAY[1,2]"), "{1,2}");
  assert.equal(oneVal(s, "SELECT %% ARRAY['b','c']"), "{b,c}");
  assert.equal(oneVal(s, "SELECT cardinality(ARRAY['a'] ## '{b,c}')"), "2");
  assert.equal(oneVal(s, "SELECT ARRAY['a'] ## $1", arrayValue([textValue("c")])), "{c}");
  assert.equal(oneVal(s, "SELECT ARRAY['a'] ## 'hello'::text"), "hello");
});

test("reserved array operators cannot be shadowed, including over registered elements", () => {
  const b = Environment.builder();
  b.registerType({
    name: "meter",
    class: "int64",
    componentId: "test/meter",
    input: (text: string) => BigInt(text),
    output: (n: bigint) => String(n),
  });
  for (const [symbol, left, right] of [
    ["&&", "integer[]", "i32[]"],
    ["?|", "jsonb", "text[]"],
    ["@>", "meter[]", "meter[]"],
    ["||", "meter", "meter[]"],
  ]) {
    b.registerFunction(fn("reserved", [left, right], "boolean"));
    assert.equal(
      errOf(() => b.registerOperator({ symbol, function: "reserved", left, right })).code(),
      "42723",
      `${left} ${symbol} ${right}`,
    );
  }
});

// A signature the slots cannot decide, or a name no type or family spells, is rejected at
// registration.
test("generic signature registration errors", () => {
  const cases: [string[], string, string, string][] = [
    [["family:nope"], "i64", "42704", "unknown argument type family:nope"],
    [["nope[]"], "i64", "42704", "unknown argument type nope[]"],
    [["i64"], "nope[]", "42704", "unknown result type nope[]"],
    [
      ["i32"],
      "anyelement",
      "42P13",
      "requires at least one input of type anyelement, anyarray, anyenum or anyrange",
    ],
    [["anycompatible"], "anyarray", "42P13", "requires at least one input of type anyelement"],
    [["anyelement"], "anyrange", "42P13", "requires at least one input of type anyrange"],
    [["anyarray"], "anycompatible", "42P13", "requires at least one input of type anycompatible"],
    [["i32"], "promoted", "42P13", "requires at least one family slot"],
    [["family:integer", "family:float"], "promoted", "42P13", "from one family"],
    [["i32"], "same_as_input:2", "42P13", "names argument 2 of 1"],
    [["i32"], "same_as_input:0", "42P13", "names argument 0 of 1"],
    [["i32"], "same_as_input:x", "42P13", "names no argument"],
    [["family:integer"], "family:integer", "42P13", "a family is not a result type"],
  ];
  for (const [args, result, code, message] of cases) {
    const e = errOf(() => Environment.builder().registerFunction(fn("f", args, result)));
    assert.equal(e.code(), code, `${args} → ${result}`);
    assert.ok(e.message.includes(message), `${args} → ${result}: ${e.message}`);
  }
  // The signatures PostgreSQL's CREATE FUNCTION accepts are accepted.
  const b = Environment.builder();
  for (const [args, result] of [
    [["anyelement"], "anyarray"],
    [["anyarray"], "anyelement"],
    [["anyrange"], "anyelement"],
    [["anyenum"], "anyelement"],
    [["anycompatiblearray"], "anycompatible"],
    [["family:integer", "family:integer"], "promoted"],
    [["i32", "text"], "same_as_input:2"],
    [["i32[][]"], "i32range"],
    [["family:float"], "text"],
  ] as [string[], string][]) {
    b.registerFunction(fn("ok", args, result));
  }
  // One signature per name: a one-member family is its type, and T[][] is T[].
  assert.equal(
    errOf(() => b.registerFunction(fn("ok", ["anyelement"], "anyelement"))).code(),
    "42723",
  );
  assert.equal(errOf(() => b.registerFunction(fn("ok", ["i32[]"], "i64"))).code(), "42723");
  b.registerFunction(fn("one", ["text"], "text"));
  assert.equal(errOf(() => b.registerFunction(fn("one", ["family:text"], "text"))).code(), "42723");
  // A lane kernel and an engine kernel take concrete scalar types only.
  const lane: HostLaneKernel = () => {};
  const laneFn = (argTypes: string[], result: string): HostFunctionSpec => ({
    name: "l",
    argTypes,
    result,
    laneKernel: lane,
  });
  assert.equal(errOf(() => b.registerFunction(laneFn(["family:integer"], "i64"))).code(), "22023");
  assert.equal(errOf(() => b.registerFunction(laneFn(["i64"], "i64[]"))).code(), "22023");
  assert.equal(
    errOf(() =>
      b.registerFunction({
        name: "k",
        argTypes: ["anyelement", "anyelement"],
        result: "anyelement",
        engineKernel: "int64_add",
      }),
    ).code(),
    "22023",
  );
  // A polymorphic pseudo-type name is no host type's.
  assert.equal(
    errOf(() =>
      b.registerType({
        name: "anyelement",
        componentId: "test/anyelement",
        class: "int64",
        input: (t: string) => BigInt(t),
        output: (v: bigint) => String(v),
      }),
    ).code(),
    "42710",
  );
  // A cast or operator binds a concrete function only.
  b.registerFunction(fn("to_text", ["anyelement"], "text"));
  assert.equal(
    errOf(() =>
      b.registerOperator({ symbol: "+", function: "ok", left: "i32", right: "i32" }),
    ).code(),
    "42883",
  );
});

// The kernel receives each argument converted to the type its call's binding decided: an integer
// family member as itself, anycompatible arguments as their common type, an array whose elements
// widen with them widened.
test("generic kernel receives the call's types", () => {
  let seen: string[] = [];
  const record: HostKernel = (_ctx, args) => {
    seen = args.map((a) => a.kind);
    return args[args.length - 1]!;
  };
  const b = Environment.builder();
  b.registerFunction(fn("pick", ["anycompatible", "anycompatible"], "anycompatible", record));
  b.registerFunction(fn("fl", ["family:float"], "same_as_input", record));
  b.registerFunction(fn("dec", ["family:decimal", "anyelement"], "same_as_input:2", record));
  const s = dbExt(b);
  for (const [sql, want] of [
    ["SELECT pick(CAST(1 AS i32), 2.5)", ["decimal", "decimal"]],
    ["SELECT pick(2.5, CAST(1 AS i16))", ["decimal", "decimal"]],
    ["SELECT pick(CAST(1 AS f32), CAST(2 AS f64))", ["f64", "f64"]],
    ["SELECT fl(CAST(1 AS f32))", ["f32"]],
    ["SELECT fl(CAST(1 AS f64))", ["f64"]],
    // An integer fills a decimal (one-member family) slot converted to decimal.
    ["SELECT dec(CAST(3 AS i32), 'x'::text)", ["decimal", "text"]],
  ] as [string, string[]][]) {
    const o = queryOutcome(s, sql);
    assert.equal(o.kind, "query", sql);
    assert.deepEqual(seen, want, sql);
  }
});

// A generic call's result is checked against the type its rule decided for the call: another kind
// is 22000, an integer outside the decided width 22003, an array element or enum label not of the
// type 22000.
test("generic result checked", () => {
  const b = Environment.builder();
  b.registerFunction(fn("as_text", ["anyelement"], "anyelement", () => textValue("x")));
  b.registerFunction(fn("big", ["family:integer"], "same_as_input", () => intValue(40000n)));
  b.registerFunction(
    fn("mixed", ["anyelement"], "anyarray", () => arrayValue([intValue(1n), textValue("y")])),
  );
  b.registerFunction(
    fn("fixed_arr", ["i32"], "i64[]", () => arrayValue([intValue(1n), nullValue()])),
  );
  const s = dbExt(b);
  assert.equal(errCode(s, "SELECT as_text(CAST(1 AS i32))"), "22000");
  assert.equal(errCode(s, "SELECT big(CAST(1 AS i16))"), "22003");
  assert.equal(errCode(s, "SELECT mixed(CAST(1 AS i64))"), "22000");
  assert.equal(oneVal(s, "SELECT as_text('a'::text)"), "x");
  assert.equal(oneVal(s, "SELECT big(CAST(1 AS i32))"), "40000");
  assert.equal(oneVal(s, "SELECT fixed_arr(1)"), "{1,NULL}");
});

// Among host candidates tied on cost, the one whose slots more arguments fill with their own type
// wins, a polymorphic slot never counting (PostgreSQL's func_select_candidate).
test("generic tie: most exact matches", () => {
  const b = Environment.builder();
  b.registerFunction({
    ...fn("tie", ["i64", "i64"], "text", () => textValue("concrete")),
    strict: false,
  });
  b.registerFunction({
    ...fn("tie", ["anyelement", "anyelement"], "text", () => textValue("generic")),
    strict: false,
  });
  const s = dbExt(b);
  assert.equal(oneVal(s, "SELECT tie(CAST(1 AS i64), NULL)"), "concrete");
  assert.equal(oneVal(s, "SELECT tie(CAST(1 AS i32), CAST(2 AS i32))"), "generic");
  assert.equal(oneVal(s, "SELECT tie('a'::text, NULL)"), "generic");
  // Two NULLs: both admit them at no cost, neither counts an exact argument, and the unknown
  // positions' categories (N against P) leave both: ambiguous (42725).
  assert.equal(errCode(s, "SELECT tie(NULL, NULL)"), "42725");
});

// A bind parameter in a polymorphic slot takes the type the other arguments bind (PostgreSQL's rule
// for an unknown argument); alone in the anyelement family it cannot be typed (42804).
test("generic parameters", () => {
  const b = Environment.builder();
  b.registerFunction(fn("pick", ["anycompatible", "anycompatible"], "anycompatible"));
  b.registerFunction(fn("same", ["anyelement"], "anyelement"));
  b.registerFunction(
    fn("twice", ["family:integer"], "same_as_input", (_ctx, a) =>
      intValue(2n * (a[0]!.kind === "int" ? a[0]!.int : 0n)),
    ),
  );
  const s = dbExt(b);
  assert.equal(oneVal(s, "SELECT pick($1, CAST(2 AS i64))", intValue(7n)), "7");
  assert.equal(oneVal(s, "SELECT twice($1)", intValue(21n)), "42");
  assert.equal(errCode(s, "SELECT same($1)", intValue(1n)), "42804");
  assert.equal(oneVal(s, "SELECT same(CAST($1 AS i32))", intValue(5n)), "5");
});
