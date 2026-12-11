// An aggregate naming an engine aggregate kernel (HostAggregateSpec.engineKernel,
// builtin-registration.md §8 item 12 (a), §7 step 6c item 3; extensibility.md §4.2.5) computes
// exactly what the built-in aggregate the kernel implements does — grouped, as a window aggregate,
// over a host type of the kernel's class — and its registration is checked against the kernel's
// contract and facts. Mirrors impl/go/engine_aggregate_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  createMemoryDatabase,
  EngineError,
  Environment,
  type EnvironmentBuilder,
  type HostAggregateSpec,
} from "../src/lib.ts";
import type { Session } from "../src/shared.ts";
import { intValue, render, type Value } from "../src/value.ts";
import { queryOutcome } from "./util.ts";

// kernelTypesBuilder is a builder with two int64-class host types (money, cents) and one int16-class
// host type (small), as engine_kernel.test.ts's.
function kernelTypesBuilder(): EnvironmentBuilder {
  const b = Environment.builder();
  const input = (text: string): bigint => BigInt(text.replace(/^\$/, ""));
  const output = (v: bigint): string => `$${v}`;
  for (const [name, cls] of [
    ["money", "int64"],
    ["cents", "int64"],
    ["small", "int16"],
  ] as const) {
    b.registerType({ name, componentId: `test/${name}`, class: cls, input, output });
  }
  return b;
}

// ka is an aggregate naming kernel, with any extra spec fields.
function ka(
  name: string,
  args: string[],
  result: string,
  kernel: string,
  extra: Partial<HostAggregateSpec> = {},
): HostAggregateSpec {
  return { name, args, result, engineKernel: kernel, ...extra };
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

// run is a query's rows and cost, or its error's code.
function run(s: Session, sql: string): string {
  try {
    const o = queryOutcome(s, sql);
    if (o.kind !== "query") throw new Error(`expected a query result for ${sql}`);
    return `rows ${JSON.stringify(o.rows.map((r) => r.map(show)))} cost ${o.cost}`;
  } catch (e) {
    if (e instanceof EngineError) return `error ${e.code()}`;
    throw e;
  }
}

test("an aggregate naming an engine kernel computes the built-in's rows and cost", () => {
  const b = kernelTypesBuilder();
  for (const a of [
    ka("total", ["i32"], "i64", "int32_sum"),
    ka("total", ["money"], "decimal", "int64_sum"),
    ka("spread", ["money"], "decimal", "integer_var_pop"),
    ka("tally", [], "i64", "star_count"),
    ka("tally", ["any"], "i64", "any_count"),
    ka("least_of", ["anyelement"], "anyelement", "any_min"),
    ka("gather", ["anyelement"], "anyarray", "any_array_agg"),
    ka("glue", ["text", "text"], "text", "text_string_agg"),
    ka("as_json", ["anyelement"], "jsonb", "any_jsonb_agg", { strict: false }),
  ]) {
    b.registerAggregate(a);
  }
  const s = createMemoryDatabase({ environment: b.build() }).session();
  s.execute("CREATE TABLE t (g i32, x i32, m money, mi i64, s text)");
  s.execute(
    "INSERT INTO t VALUES (1, 10, '$5', 5, 'a'), (1, 2147483647, '$7', 7, 'b'), (2, NULL, NULL, NULL, NULL), (2, -3, '$-2', -2, 'c')",
  );
  const same = (mine: string, builtin: string): void => {
    assert.equal(run(s, mine), run(s, builtin), mine);
  };
  same(
    "SELECT g, total(x), tally(*), tally(x), least_of(s), gather(x ORDER BY x), glue(s, ',' ORDER BY s), as_json(s ORDER BY s) FROM t GROUP BY g ORDER BY g",
    "SELECT g, sum(x), count(*), count(x), min(s), array_agg(x ORDER BY x), string_agg(s, ',' ORDER BY s), jsonb_agg(s ORDER BY s) FROM t GROUP BY g ORDER BY g",
  );
  same("SELECT total(m), spread(m) FROM t", "SELECT sum(mi), var_pop(mi) FROM t");
  same(
    "SELECT g, x, total(x) OVER (ORDER BY x), tally(*) OVER (), least_of(x) OVER (PARTITION BY g) FROM t ORDER BY g, x",
    "SELECT g, x, sum(x) OVER (ORDER BY x), count(*) OVER (), min(x) OVER (PARTITION BY g) FROM t ORDER BY g, x",
  );
  same(
    "SELECT gather(DISTINCT g ORDER BY g), total(x) FILTER (WHERE g = 1) FROM t",
    "SELECT array_agg(DISTINCT g ORDER BY g), sum(x) FILTER (WHERE g = 1) FROM t",
  );
  // The kernel decides a polymorphic result: an array argument stacks one dimension deeper.
  same(
    "SELECT gather(ARRAY[x, g] ORDER BY x) FROM t",
    "SELECT array_agg(ARRAY[x, g] ORDER BY x) FROM t",
  );
  same(
    `SELECT least_of(s COLLATE "C") OVER (), least_of(s) FROM t`,
    `SELECT min(s COLLATE "C") OVER (), min(s) FROM t`,
  );
  // min's missing order is the built-in's.
  assert.equal(run(s, "SELECT least_of(j) FROM (SELECT '{}'::json AS j) s"), "error 42883");
  assert.equal(run(s, "SELECT min(j) FROM (SELECT '{}'::json AS j) s"), "error 42883");
  for (const [mine, builtin] of [
    [
      "SELECT gather(DISTINCT j) FROM (SELECT '{}'::json AS j) s",
      "SELECT array_agg(DISTINCT j) FROM (SELECT '{}'::json AS j) s",
    ],
    [
      "SELECT gather(DISTINCT j) OVER () FROM (SELECT '{}'::json AS j) s",
      "SELECT array_agg(DISTINCT j) OVER () FROM (SELECT '{}'::json AS j) s",
    ],
    [
      "SELECT as_json(DISTINCT j) FROM (SELECT '{}'::json AS j) s",
      "SELECT jsonb_agg(DISTINCT j) FROM (SELECT '{}'::json AS j) s",
    ],
    ["SELECT least_of(x ORDER BY x) OVER () FROM t", "SELECT min(x ORDER BY x) OVER () FROM t"],
    ["SELECT tally(*) FILTER (WHERE x) FROM t", "SELECT count(*) FILTER (WHERE x) FROM t"],
  ] as const) {
    assert.equal(run(s, mine), run(s, builtin), mine);
  }
});

// A bit aggregate over an integer-class host type declared to return its carrier folds the host
// value as that carrier — in a one-row group too, where the first input is the whole result.
// Mirrors Go's TestEngineKernelAggregateBitsOverHostType.
test("a bit aggregate over a host integer type returns its carrier", () => {
  const b = kernelTypesBuilder();
  b.registerAggregate(ka("bits_or", ["small"], "i16", "int16_bit_or"));
  b.registerAggregate(ka("bits_and", ["small"], "i16", "int16_bit_and"));
  const s = createMemoryDatabase({ environment: b.build() }).session();
  s.execute("CREATE TABLE t (g i32, sm small, si i16)");
  s.execute("INSERT INTO t VALUES (1, '$5', 5), (2, '$5', 5), (2, '$3', 3), (3, NULL, NULL)");
  for (const [mine, builtin] of [
    [
      "SELECT g, bits_or(sm), bits_and(sm), bits_or(sm) + 1::i16 FROM t GROUP BY g ORDER BY g",
      "SELECT g, bit_or(si), bit_and(si), bit_or(si) + 1::i16 FROM t GROUP BY g ORDER BY g",
    ],
    [
      "SELECT g, bits_or(sm) OVER (PARTITION BY g) FROM t ORDER BY g",
      "SELECT g, bit_or(si) OVER (PARTITION BY g) FROM t ORDER BY g",
    ],
  ] as const) {
    assert.equal(run(s, mine), run(s, builtin), mine);
  }
});

// A host aggregate's argument may be a family slot (extensibility.md §4.2.5): it takes every member
// at no cost and any type that converts into the family implicitly; an engine kernel's contract slot
// must admit every member. A callback aggregate may take a family or an "any" slot.
test("a host aggregate's argument may be a family slot", () => {
  const b = kernelTypesBuilder();
  const count = (_ctx: unknown, state: Value): Value =>
    intValue((state as { kind: "int"; int: bigint }).int + 1n);
  b.registerAggregate(ka("mean", ["family:integer"], "decimal", "integer_avg"));
  for (const [name, arg] of [
    ["countish", "family:float"],
    ["countany", "any"],
  ] as const) {
    b.registerAggregate({
      name,
      args: [arg],
      state: "i64",
      result: "i64",
      step: count,
      initial: intValue(0n),
    });
  }
  assert.equal(
    errOf(() => b.registerAggregate(ka("bad", ["family:float"], "decimal", "integer_avg"))).code(),
    "22023",
  );
  const s = createMemoryDatabase({ environment: b.build() }).session();
  s.execute("CREATE TABLE t (a i16, b i32, c i64, f f32, d f64)");
  s.execute(
    "INSERT INTO t VALUES (1, 10, 100, 1.5, 2.5), (2, 20, 200, NULL, 3.5), (NULL, NULL, NULL, 2.5, NULL)",
  );
  const rows = (sql: string): string => run(s, sql).replace(/ cost \d+$/, "");
  assert.equal(
    rows(
      "SELECT mean(a), mean(b), mean(c), countish(f), countish(d), countany(a), countany(f) FROM t",
    ),
    rows("SELECT avg(a), avg(b), avg(c), count(f), count(d), count(a), count(f) FROM t"),
  );
  assert.equal(run(s, "SELECT mean(f) FROM t"), "error 42883");
});

test("an aggregate naming an engine kernel: the registration's errors", () => {
  const cases: [HostAggregateSpec, string, string][] = [
    [ka("a", ["i32"], "i64", "int32_summ"), "42883", 'engine kernel "int32_summ" does not exist'],
    [
      ka("a", ["anyelement"], "anyelement", "any_mode"),
      "0A000",
      "engine kernel any_mode is not offered to a registration",
    ],
    [ka("a", ["i64", "i64"], "i64", "int64_add"), "22023", "is not an aggregate kernel"],
    [ka("a", ["i32", "i32"], "i64", "int32_sum"), "22023", "takes 1 arguments, not 2"],
    [ka("a", ["text"], "i64", "int32_sum"), "22023", "does not accept text as argument 1"],
    [ka("a", ["i32"], "decimal", "int32_sum"), "22023", "does not return decimal"],
    [ka("a", ["i32"], "i64", "any_min"), "22023", "does not accept i32 as argument 1"],
    [ka("a", ["small"], "small", "int16_bit_and"), "0A000", "cannot return host type small"],
    [ka("a", ["i32"], "i64", "int32_sum", { cost: 2n }), "22023", "charges its own cost"],
    [ka("a", ["i32"], "i64", "int32_sum", { strict: true }), "22023", "has strict = false"],
    [
      ka("a", ["i32"], "i64", "int32_sum", { volatility: "stable" }),
      "22023",
      "has volatility = immutable",
    ],
    [ka("a", ["i32"], "i64", "int32_sum", { initial: intValue(0n) }), "22023", "declares no step"],
    [ka("a", ["i32"], "i64", "int32_sum", { state: "i64" }), "22023", "declares no step"],
    [
      ka("a", ["i32"], "i64", "int32_sum", { componentId: "" }),
      "22023",
      "component identity must not be empty",
    ],
    [ka("abs", ["i32"], "i64", "int32_sum"), "42723", "a built-in function has this name"],
    [ka("a", ["no_type"], "i64", "int32_sum"), "42704", "unknown argument type"],
  ];
  for (const [spec, code, msg] of cases) {
    const err = errOf(() => kernelTypesBuilder().registerAggregate(spec));
    assert.equal(err.code(), code, `${spec.engineKernel}: ${err.message}`);
    assert.ok(
      err.message.includes(msg),
      `${spec.engineKernel}: message ${err.message} lacks ${msg}`,
    );
  }
  // A callback aggregate still declares its state.
  assert.equal(
    errOf(() =>
      kernelTypesBuilder().registerAggregate({
        name: "a",
        args: ["i64"],
        result: "i64",
        step: (_ctx, st) => st,
      }),
    ).code(),
    "22023",
  );
  // A function, a cast or a function definition naming an aggregate kernel.
  const b = kernelTypesBuilder();
  assert.equal(
    errOf(() =>
      b.registerFunction({
        name: "f",
        argTypes: ["i32"],
        result: "i64",
        engineKernel: "int32_sum",
      }),
    ).code(),
    "22023",
  );
  assert.equal(
    errOf(() =>
      b.registerCast({
        source: "money",
        target: "decimal",
        engineKernel: "int64_sum",
        context: "explicit",
      }),
    ).code(),
    "22023",
  );
  const s = createMemoryDatabase().session();
  assert.equal(
    errOf(() =>
      s.execute("CREATE FUNCTION f(i32) RETURNS i64 LANGUAGE internal AS 'int32_sum'"),
    ).code(),
    "42883",
  );
});

// CREATE AGGREGATE … (KERNEL = 'k') checks what registerAggregate({ engineKernel }) checks, with its
// codes and messages (the subject "aggregate a" for "host aggregate a"), and computes what the
// registration computes (builtin-registration.md §8 item 12 (a)).
test("CREATE AGGREGATE naming a kernel matches the registration", () => {
  const s = createMemoryDatabase({ environment: kernelTypesBuilder().build() }).session();
  const cases: [string, HostAggregateSpec, string][] = [
    [
      "CREATE AGGREGATE a(i32) (KERNEL = 'int32_summ')",
      ka("a", ["i32"], "i64", "int32_summ"),
      "42883",
    ],
    [
      "CREATE AGGREGATE a(anyelement) (KERNEL = 'any_mode')",
      ka("a", ["anyelement"], "anyelement", "any_mode"),
      "0A000",
    ],
    [
      "CREATE AGGREGATE a(i64, i64) (KERNEL = 'int64_add')",
      ka("a", ["i64", "i64"], "i64", "int64_add"),
      "22023",
    ],
    [
      "CREATE AGGREGATE a(i32, i32) (KERNEL = 'int32_sum')",
      ka("a", ["i32", "i32"], "i64", "int32_sum"),
      "22023",
    ],
    [
      "CREATE AGGREGATE a(text) (KERNEL = 'int32_sum')",
      ka("a", ["text"], "i64", "int32_sum"),
      "22023",
    ],
    ["CREATE AGGREGATE a(i32) (KERNEL = 'any_min')", ka("a", ["i32"], "i64", "any_min"), "22023"],
    ["CREATE AGGREGATE a(*) (KERNEL = 'any_count')", ka("a", [], "i64", "any_count"), "22023"],
  ];
  for (const [sql, spec, code] of cases) {
    const apiErr = errOf(() => kernelTypesBuilder().registerAggregate(spec));
    const sqlErr = errOf(() => s.execute(sql));
    assert.equal(apiErr.code(), code, `${sql}: ${apiErr.message}`);
    assert.equal(sqlErr.code(), code, `${sql}: ${sqlErr.message}`);
    assert.equal(sqlErr.message, apiErr.message.replace("host aggregate a", "aggregate a"), sql);
  }
  // The registration and the definition compute the same aggregate over a host type of the kernel's
  // class.
  const b = kernelTypesBuilder();
  b.registerAggregate(ka("api_total", ["money"], "decimal", "int64_sum"));
  const s2 = createMemoryDatabase({ environment: b.build() }).session();
  s2.execute("CREATE AGGREGATE sql_total(money) (KERNEL = 'int64_sum')");
  s2.execute("CREATE TABLE t (m money)");
  s2.execute("INSERT INTO t VALUES ('$5'), ('$9223372036854775807'), (NULL)");
  const got = run(s2, "SELECT sql_total(m) FROM t");
  assert.match(got, /^rows /);
  assert.equal(got, run(s2, "SELECT api_total(m) FROM t"));
});
