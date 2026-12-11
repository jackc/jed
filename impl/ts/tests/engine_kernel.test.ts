// Host functions naming engine kernels (spec/design/builtin-registration.md §3.2 item 5, D2, D3;
// extensibility.md §4.2.5): what the corpus (types/host_engine_kernels_jed.test) cannot express —
// the registration's rejections, the public enumeration, the facts a registration takes from the
// catalog, and that the binding is the built-in's node. Mirrors impl/go/engine_kernel_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import { COSTS } from "../src/costs.ts";
import {
  AGGREGATE_KERNEL_PLANS,
  aggregateKernelAt,
  aggregateKernelsOf,
  bindAggregateKernel,
  ENGINE_KERNEL_BINDERS,
  engineKernelNamed,
  handAggregateKernel,
  handAggregateKernels,
  rowKernelAt,
  WINDOW_KERNEL_PLANS,
  windowKernelAt,
} from "../src/engine_kernel.ts";
import {
  type AggPlan,
  type ResolvedType,
  type RExpr,
  resolvedTypeEqual,
  type WindowPlan,
} from "../src/executor.ts";
import { hostCallNode } from "../src/host_resolve.ts";
import {
  BYTEA_RT,
  DATE_RT,
  INTERVAL_RT,
  JSON_RT,
  JSONB_RT,
  TIME_RT,
  TIMESTAMP_RT,
  UUID_RT,
} from "../src/host_type.ts";
import { ENGINE_KERNEL_ROWS } from "../src/kernels_gen.ts";
import {
  createMemoryDatabase,
  EngineError,
  engineKernels,
  Environment,
  type EnvironmentBuilder,
  type HostFunctionSpec,
} from "../src/lib.ts";
import type { Session } from "../src/shared.ts";
import {
  AMBIGUOUS_OPERATOR,
  matchBinaryOperator,
  prefixOperatorFor,
} from "../src/reserved_operators.ts";
import { SET_KERNEL_BINDERS } from "../src/reserved_set_functions.ts";
import { builtinTier } from "../src/reserved_tier.ts";
import { resolvedTypeOf, rtName } from "../src/scope.ts";
import type { ScalarType } from "../src/types.ts";
import { render, type Value } from "../src/value.ts";
import { queryOutcome } from "./util.ts";

// kernelTypesBuilder is a builder with two int64-class host types (money, cents) and one int16-class
// host type (small).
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

// kf is a registration naming kernel, with any extra spec fields.
function kf(
  name: string,
  argTypes: string[],
  result: string,
  kernel: string,
  extra: Partial<HostFunctionSpec> = {},
): HostFunctionSpec {
  return { name, argTypes, result, engineKernel: kernel, ...extra };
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

function dbExt(b: EnvironmentBuilder, stmts: string[]): Session {
  const s = createMemoryDatabase({ environment: b.build() }).session();
  for (const stmt of stmts) s.execute(stmt);
  return s;
}

function rowsOf(s: Session, sql: string): Value[][] {
  const o = queryOutcome(s, sql);
  if (o.kind !== "query") throw new Error(`expected a query result for ${sql}`);
  return o.rows;
}

function oneVal(s: Session, sql: string): string {
  const rows = rowsOf(s, sql);
  assert.equal(rows.length, 1, sql);
  return render(rows[0]![0]!);
}

// explainText is an EXPLAIN's rows, one cell per line.
function explainText(s: Session, sql: string): string {
  return rowsOf(s, sql)
    .flatMap((r) => r.map((v) => (v.kind === "null" ? "NULL" : render(v))))
    .join("\n");
}

// The hand-written binders bind exactly the kernels the catalog lists: a window kernel by its window
// plan, an aggregate kernel by its accumulator plan, a set-returning kernel by its row source, every
// other kernel by a node binder.
test("the hand-written binders bind exactly the kernels the catalog lists", () => {
  for (const k of ENGINE_KERNEL_ROWS) {
    const node = ENGINE_KERNEL_BINDERS.has(k.name);
    const window = WINDOW_KERNEL_PLANS.has(k.name);
    const agg = AGGREGATE_KERNEL_PLANS.has(k.name);
    const set = SET_KERNEL_BINDERS.has(k.name);
    assert.ok(
      [node, window, agg, set].filter((b) => b).length === 1 &&
        window === (k.window === true) &&
        agg === (k.aggregate === true) &&
        set === (k.setReturning === true),
      `kernel ${k.name}: node binder ${node}, window plan ${window}, accumulator plan ${agg}, row source ${set}, window kernel ${k.window === true}, aggregate kernel ${k.aggregate === true}, set kernel ${k.setReturning === true}`,
    );
  }
  const catalog = ENGINE_KERNEL_ROWS.map((k) => k.name).sort();
  const bound = [
    ...ENGINE_KERNEL_BINDERS.keys(),
    ...WINDOW_KERNEL_PLANS.keys(),
    ...AGGREGATE_KERNEL_PLANS.keys(),
    ...SET_KERNEL_BINDERS.keys(),
  ].sort();
  assert.deepEqual(bound, catalog);
});

test("engineKernels lists the generated catalog's offered kernels, row for row, as a fresh copy", () => {
  const list = engineKernels();
  const offered = ENGINE_KERNEL_ROWS.filter((k) => k.host);
  assert.equal(list.length, offered.length);
  list.forEach((info, i) => {
    const k = offered[i]!;
    assert.equal(info.name, k.name);
    assert.equal(info.volatility, k.volatility);
    assert.equal(info.strict, k.strict);
    assert.equal(info.traps, k.traps);
    assert.equal(info.preservesEquality, k.preservesEquality);
    assert.equal(info.keepsInputs, k.keepsInputs);
    assert.equal(info.cost, BigInt(k.cost));
    assert.equal(info.resultByteCost, BigInt(k.resultByteCost));
    assert.deepEqual(info.errors, [...k.errors]);
    assert.equal(info.aggregate, k.aggregate === true);
    assert.equal(info.args.length, k.args.length);
    [...info.args, info.result].forEach((s, j) => {
      const want = j < k.args.length ? k.args[j]! : k.result;
      assert.deepEqual(s.classes, [...want.classes], `${k.name} slot ${j}`);
      assert.deepEqual(s.types, [...want.builtins], `${k.name} slot ${j}`);
      assert.equal(s.polymorphic, want.polymorphic ?? "", `${k.name} slot ${j}`);
    });
  });
  const byName = new Map(list.map((info) => [info.name, info]));
  const add = byName.get("int64_add")!;
  assert.deepEqual(add.args[0]!.classes, ["int16", "int32", "int64"]);
  assert.deepEqual(add.args[0]!.types, ["i16", "i32", "i64"]);
  assert.equal(add.traps, true);
  assert.equal(add.preservesEquality, false);
  assert.equal(add.volatility, "immutable");
  assert.equal(add.strict, true);
  assert.deepEqual(add.errors, ["22003"]);
  assert.equal(add.cost, COSTS.operatorEval);
  const upper = byName.get("text_upper")!;
  assert.deepEqual(upper.args[0]!.classes, []);
  assert.deepEqual(upper.args[0]!.types, ["text"]);
  assert.equal(upper.traps, false);
  assert.equal(upper.preservesEquality, true);
  const min = byName.get("any_min")!;
  assert.ok(min.aggregate && !min.strict, "any_min");
  assert.equal(min.args[0]!.polymorphic, "anyelement");
  assert.equal(min.result.polymorphic, "anyelement");
  assert.equal(byName.get("text_concat")!.resultByteCost, COSTS.scalarByte);
  // The list is a copy.
  list[0]!.args[0]!.types[0] = "mutated";
  list[0]!.errors[0] = "mutated";
  const again = engineKernels();
  assert.notEqual(again[0]!.args[0]!.types[0], "mutated");
  assert.notEqual(again[0]!.errors[0], "mutated");
});

test("a registration must meet the kernel's contract (22023); an unknown kernel is 42883", () => {
  const cases: [string[], string, string, string, string][] = [
    [
      ["text", "money"],
      "money",
      "int64_add",
      "22023",
      "engine kernel int64_add does not accept text as argument 1 (it takes a type of class int16 or a type of class int32 or a type of class int64)",
    ],
    [
      ["small", "money"],
      "i32",
      "int32_add",
      "22023",
      "engine kernel int32_add does not accept money as argument 2",
    ],
    [["small", "i64"], "i32", "int32_add", "22023", "does not accept i64 as argument 2"],
    [
      ["money", "money"],
      "i32",
      "int64_add",
      "22023",
      "engine kernel int64_add does not return i32 (it returns a type of class int64)",
    ],
    [["money", "money"], "text", "int64_add", "22023", "does not return text"],
    [["money"], "money", "int64_add", "22023", "engine kernel int64_add takes 2 arguments, not 1"],
    [["money", "money"], "i32", "int32_add", "22023", "does not accept money as argument 1"],
    [["money", "money", "money"], "money", "int64_add", "22023", "takes 2 arguments, not 3"],
    [
      ["money"],
      "text",
      "text_upper",
      "22023",
      "engine kernel text_upper does not accept money as argument 1 (it takes text)",
    ],
    [
      ["text"],
      "money",
      "text_upper",
      "22023",
      "engine kernel text_upper does not return money (it returns text)",
    ],
    [["text"], "i64", "text_length", "22023", "does not return i64 (it returns i32)"],
    [
      ["money", "money"],
      "money",
      "int64_plus",
      "42883",
      'engine kernel "int64_plus" does not exist',
    ],
    [["money", "money"], "money", "", "42883", 'engine kernel "" does not exist'],
  ];
  for (const [args, result, kernel, code, message] of cases) {
    const b = kernelTypesBuilder();
    const err = errOf(() => b.registerFunction(kf("f", args, result, kernel)));
    assert.equal(err.code(), code, `${args} → ${result}`);
    assert.ok(err.message.includes(message), `${err.message} should contain ${message}`);
  }
  // Each width's class contract: an int16 kernel takes an int16-class host type and i16, not i64;
  // the same kernel serves a built-in signature and a host one.
  const b = kernelTypesBuilder();
  b.registerFunction(kf("s_add", ["small", "small"], "small", "int16_add"));
  b.registerFunction(kf("s_add", ["i16", "i16"], "i16", "int16_add"));
  b.registerFunction(kf("m_from", ["i64", "money"], "cents", "int64_add"));
  b.registerFunction(kf("sub3", ["text", "i16", "i64"], "text", "text_substr"));
  assert.equal(
    errOf(() => b.registerFunction(kf("s_add", ["i64", "i64"], "i64", "int16_add"))).code(),
    "22023",
  );
  // A callback and a kernel name together are not exactly one kernel.
  assert.equal(
    errOf(() =>
      b.registerFunction(
        kf("both", ["money", "money"], "money", "int64_add", { kernel: (_ctx, a) => a[0]! }),
      ),
    ).code(),
    "22023",
  );
});

// A catalog row's kernel that kernels.toml does not offer (host = false, builtin-registration.md §7
// step 6c items 1 and 3: text_substring_regex needs a pattern compiled at resolve) is 0A000 wherever
// a registration could name it — a host function, a cast, a CREATE FUNCTION definition — and
// engineKernels does not list it; an unknown name stays 42883.
test("an unoffered kernel is 0A000 wherever a registration names it", () => {
  const k = engineKernelNamed("text_substring_regex");
  assert.ok(k !== null && !k.host, "text_substring_regex is a catalog kernel not offered");
  assert.ok(!engineKernels().some((info) => info.name === "text_substring_regex"));
  const b = kernelTypesBuilder();
  const err = errOf(() =>
    b.registerFunction(kf("pick", ["text", "text"], "text", "text_substring_regex")),
  );
  assert.equal(err.code(), "0A000");
  assert.ok(
    err.message.includes("engine kernel text_substring_regex is not offered to a registration"),
    err.message,
  );
  assert.equal(
    errOf(() =>
      b.registerCast({
        source: "money",
        target: "i64",
        engineKernel: "text_regex_match",
        context: "explicit",
      }),
    ).code(),
    "0A000",
  );
  const s = createMemoryDatabase().session();
  assert.equal(
    errOf(() =>
      s.execute(
        "CREATE FUNCTION pick(text, text) RETURNS text LANGUAGE internal AS 'text_substring_regex'",
      ),
    ).code(),
    "0A000",
  );
  assert.equal(
    errOf(() =>
      s.execute(
        "CREATE FUNCTION root(decimal) RETURNS decimal LANGUAGE internal AS 'decimal_root'",
      ),
    ).code(),
    "42883",
  );
});

test("a registration takes the kernel's facts for every fact it does not declare", () => {
  const b = kernelTypesBuilder();
  b.registerFunction(kf("m_add", ["money", "money"], "money", "int64_add"));
  b.registerFunction(kf("shout", ["text"], "text", "text_upper"));
  b.registerFunction(kf("glue", ["text", "text"], "text", "text_concat"));
  const reg = b.build().hostFunctions()!;
  ["int64_add", "text_upper", "text_concat"].forEach((name, i) => {
    const hf = reg.functionAt(i);
    const k = engineKernelNamed(name)!;
    assert.equal(hf.ekernel, k, name);
    assert.equal(hf.volatility, k.volatility, name);
    assert.equal(hf.traps, k.traps, name);
    assert.equal(hf.preservesEquality, k.preservesEquality, name);
    assert.equal(hf.strict, k.strict, name);
    assert.equal(hf.cost, BigInt(k.cost), name);
    assert.equal(hf.perByte, 0n, name);
  });
});

// A declared fact must equal the kernel's: one that differs, weaker or stronger, is 22023, as is any
// declared cost (builtin-registration.md D12 sub-question c).
test("a declared fact must equal the kernel's; a different one or a cost is 22023", () => {
  const m2 = ["money", "money"];
  const cases: [HostFunctionSpec, string][] = [
    [
      kf("f", m2, "money", "int64_add", { traps: false }),
      "host function f: engine kernel int64_add has traps = true; the registration declares traps = false",
    ],
    [
      kf("f", m2, "money", "int64_add", { preservesEquality: true }),
      "has preserves_equality = false; the registration declares preserves_equality = true",
    ],
    [
      kf("f", m2, "money", "int64_add", { strict: false }),
      "has strict = true; the registration declares strict = false",
    ],
    [
      kf("f", m2, "money", "int64_add", { volatility: "stable" }),
      "host function f: engine kernel int64_add has volatility = immutable; the registration declares volatility = stable",
    ],
    [
      kf("f", m2, "money", "int64_add", { volatility: "volatile" }),
      "has volatility = immutable; the registration declares volatility = volatile",
    ],
    [
      kf("f", ["text"], "text", "text_upper", { traps: true }),
      "engine kernel text_upper has traps = false; the registration declares traps = true",
    ],
    [
      kf("f", ["text"], "text", "text_upper", { preservesEquality: false }),
      "has preserves_equality = true; the registration declares preserves_equality = false",
    ],
    [
      kf("f", m2, "money", "int64_add", { keepsInputs: true }),
      "has keeps_inputs = false; the registration declares keeps_inputs = true",
    ],
    [
      kf("f", ["text", "text"], "text", "text_concat", { keepsInputs: false }),
      "has keeps_inputs = true; the registration declares keeps_inputs = false",
    ],
    [kf("f", m2, "money", "int64_add", { cost: 1n }), "charges its own cost"],
    [kf("f", ["text"], "text", "text_upper", { sizeCost: 1n }), "charges its own cost"],
  ];
  for (const [spec, message] of cases) {
    const b = kernelTypesBuilder();
    const err = errOf(() => b.registerFunction(spec));
    assert.equal(err.code(), "22023");
    assert.ok(err.message.includes(message), `${err.message} should contain ${message}`);
  }
  // Restating the kernel's own facts is accepted, and the call is the built-in's: it folds and backs
  // an index.
  const b = kernelTypesBuilder();
  b.registerFunction(
    kf("i_add", m2, "money", "int64_add", {
      volatility: "immutable",
      traps: true,
      strict: true,
      preservesEquality: false,
      componentId: "test/i_add",
    }),
  );
  b.registerFunction(
    kf("t_upper", ["text"], "text", "text_upper", { traps: false, preservesEquality: true }),
  );
  const reg = b.build().hostFunctions()!;
  ["int64_add", "text_upper"].forEach((name, i) => {
    const hf = reg.functionAt(i);
    const k = engineKernelNamed(name)!;
    assert.equal(hf.volatility, k.volatility, name);
    assert.equal(hf.traps, k.traps, name);
    assert.equal(hf.preservesEquality, k.preservesEquality, name);
    assert.equal(hf.strict, k.strict, name);
  });
  const s = dbExt(b, [
    "CREATE TABLE t (id i64 PRIMARY KEY, a money, s text)",
    "INSERT INTO t VALUES (1, '$2', 'x'), (2, '$3', 'y')",
  ]);
  const imm = explainText(s, "EXPLAIN (VERBOSE, COSTS FALSE) SELECT i_add('$1', '$2')");
  assert.ok(imm.includes("'$3'"), `immutable kernel call not folded: ${imm}`);
  s.execute("CREATE INDEX t_i ON t (i_add(a, a))");
  assert.equal(oneVal(s, "SELECT i_add(a, a) FROM t WHERE id = 2"), "$6");
});

test("a call binds to the built-in's own node, with the registration on its kreg", () => {
  const cases: [string, string[], string, RExpr["kind"]][] = [
    ["int64_add", ["money", "money"], "money", "arith"],
    ["int64_add", ["i64", "i64"], "i64", "arith"],
    ["int64_neg", ["money"], "money", "neg"],
    ["int64_abs", ["money"], "money", "scalarFunc"],
    ["text_upper", ["text"], "text", "casing"],
    ["text_concat", ["text", "text"], "text", "scalarFunc"],
    // Operator row kernels, offered once their rows resolve through the public path
    // (builtin-registration.md §7 step 6c item 3).
    ["float_add", ["f64", "f64"], "f64", "arith"],
    ["interval_add", ["interval", "interval"], "interval", "arith"],
    ["text_like", ["text", "text"], "boolean", "like"],
  ];
  for (const [kernel, args, result, kind] of cases) {
    const b = kernelTypesBuilder();
    b.registerFunction(kf("f", args, result, kernel));
    const reg = b.build().hostFunctions()!;
    const rargs: RExpr[] = args.map((_, i) => ({ kind: "column", index: i }));
    const { node, type } = hostCallNode(reg, 0, "f", rargs, false);
    const kreg = (node as { kreg?: { fn: number; label: string; hostResult: unknown } }).kreg;
    assert.equal(node.kind, kind, kernel);
    assert.ok(kreg !== undefined, `${kernel}: no kreg`);
    assert.equal(kreg.fn, 0);
    assert.equal(kreg.label, "f");
    assert.equal(kreg.hostResult !== null, result === "money", `${kernel}: host result`);
    // interval has no scalar member: its type is its entry (builtin-registration.md §3.6 item 5),
    // the node computing at its class's carrier with no host result to bind.
    assert.equal(
      type.kind === "host",
      result === "money" || result === "interval",
      `${kernel}: result type`,
    );
  }
});

test("overflow over a host result is the result type's own 22003; over a built-in, the built-in's", () => {
  const b = kernelTypesBuilder();
  b.registerFunction(kf("m_add", ["money", "money"], "money", "int64_add"));
  b.registerFunction(kf("to_cents", ["i64", "i64"], "cents", "int64_add"));
  b.registerFunction(kf("s_add", ["small", "small"], "small", "int16_add"));
  b.registerFunction(kf("s_neg", ["small"], "small", "int16_neg"));
  b.registerFunction(kf("s_abs", ["small"], "small", "int16_abs"));
  b.registerFunction(kf("i_add", ["i16", "i16"], "i16", "int16_add"));
  const s = dbExt(b, [
    "CREATE TABLE t (id i64 PRIMARY KEY, m money, x i64, p small, q i16)",
    "INSERT INTO t VALUES (1, '$9223372036854775807', 9223372036854775807, '$32767', 32767), (2, '$1', 1, '$-32768', -32768)",
  ]);
  for (const [sql, message] of [
    ["SELECT m_add(m, m) FROM t WHERE id = 1", "value out of range for type money"],
    ["SELECT to_cents(x, x) FROM t WHERE id = 1", "value out of range for type cents"],
    ["SELECT s_add(p, p) FROM t WHERE id = 1", "value out of range for type small"],
    ["SELECT s_neg(p) FROM t WHERE id = 2", "value out of range for type small"],
    ["SELECT s_abs(p) FROM t WHERE id = 2", "value out of range for type small"],
    ["SELECT i_add(q, q) FROM t WHERE id = 1", "value out of range for type i16"],
  ] as const) {
    const err = errOf(() => rowsOf(s, sql));
    assert.equal(err.code(), "22003", sql);
    assert.ok(err.message.endsWith(message), `${sql}: ${err.message}, want ${message}`);
  }
  for (const [sql, want] of [
    ["SELECT m_add(m, m) FROM t WHERE id = 2", "$2"],
    ["SELECT s_add(p, '$1') FROM t WHERE id = 2", "$-32767"],
    ["SELECT s_abs(s_add(p, '$1')) FROM t WHERE id = 2", "$32767"],
    ["SELECT s_neg(s_add(p, '$1')) FROM t WHERE id = 2", "$32767"],
  ] as const) {
    assert.equal(oneVal(s, sql), want, sql);
  }
});

// Kernel casts (builtin-registration.md §3.5 item 3): a function naming an engine kernel backs a
// cast, and a cast names an integer conversion kernel directly with no function. Each runs as the
// kernel's built-in node, on one value and element-wise, with the result type's own range error.
test("kernel casts: a function naming a kernel, and a kernel named directly", () => {
  const b = kernelTypesBuilder();
  b.registerFunction(kf("m_abs", ["money"], "cents", "int64_abs"));
  for (const c of [
    { source: "money", target: "cents", function: "m_abs", context: "explicit" },
    {
      source: "small",
      target: "money",
      engineKernel: "int16_to_int64",
      context: "implicit",
      cost: 2,
    },
    { source: "money", target: "small", engineKernel: "int64_to_int16", context: "assignment" },
    { source: "i32", target: "small", engineKernel: "int32_to_int16", context: "explicit" },
  ] as const) {
    b.registerCast(c);
  }
  const s = dbExt(b, [
    "CREATE TABLE t (id i64 PRIMARY KEY, m money, p small)",
    "INSERT INTO t VALUES (1, '$-5', '$7'), (2, '$40000', '$-3')",
  ]);
  for (const [sql, want] of [
    ["SELECT CAST(m AS cents) FROM t WHERE id = 1", "$5"],
    ["SELECT p::money FROM t WHERE id = 1", "$7"],
    ["SELECT CAST(12::i32 AS small)", "$12"],
    ["SELECT CAST('{$1,NULL,$-2}'::small[] AS money[])", "{$1,NULL,$-2}"],
    ["SELECT count(*) FROM t WHERE m = p", "0"],
  ] as const) {
    assert.equal(oneVal(s, sql), want, sql);
  }
  for (const [sql, message] of [
    ["SELECT m::small FROM t WHERE id = 2", "value out of range for type small"],
    ["SELECT CAST(40000::i32 AS small)", "value out of range for type small"],
  ] as const) {
    const err = errOf(() => rowsOf(s, sql));
    assert.equal(err.code(), "22003", sql);
    assert.ok(err.message.endsWith(message), `${sql}: ${err.message}, want ${message}`);
  }
  // The kernel cast's entry is no SQL-callable function.
  assert.throws(() => rowsOf(s, 'SELECT ""(p) FROM t'));
});

// registerCast's errors (builtin-registration.md D1, D9, §3.5): ownership (42501, before the same-type
// check), a coercion cost on a non-implicit cast or below 1 (22023), an unknown kernel (42883), a
// kernel whose contract does not admit the pair (22023), and a duplicate pair (42710).
test("registerCast's errors and their order", () => {
  const b = kernelTypesBuilder();
  b.registerFunction({
    name: "i_to_d",
    argTypes: ["i32"],
    result: "decimal",
    kernel: () => ({ kind: "null" }),
  });
  b.registerCast({
    source: "small",
    target: "money",
    engineKernel: "int16_to_int64",
    context: "implicit",
  });
  for (const [c, want] of [
    [{ source: "i32", target: "decimal", function: "i_to_d", context: "explicit" }, "42501"],
    [{ source: "boolean", target: "numeric", function: "i_to_d", context: "assignment" }, "42501"],
    [
      { source: "i32", target: "i64", engineKernel: "int32_to_int64", context: "implicit" },
      "42501",
    ],
    [{ source: "i32", target: "i32", function: "nosuch", context: "explicit" }, "42501"],
    [{ source: "nosuch", target: "money", function: "f", context: "explicit" }, "42704"],
    [{ source: "money", target: "money", function: "f", context: "explicit" }, "42P17"],
    [
      {
        source: "money",
        target: "small",
        engineKernel: "int64_to_int16",
        context: "explicit",
        cost: 1,
      },
      "22023",
    ],
    [
      {
        source: "small",
        target: "cents",
        engineKernel: "int16_to_int64",
        context: "implicit",
        cost: 0,
      },
      "22023",
    ],
    [{ source: "small", target: "cents", engineKernel: "nosuch", context: "implicit" }, "42883"],
    [
      { source: "money", target: "cents", engineKernel: "int16_to_int64", context: "implicit" },
      "22023",
    ],
    [{ source: "small", target: "cents", engineKernel: "int16_add", context: "implicit" }, "22023"],
    [
      { source: "small", target: "money", engineKernel: "int16_to_int64", context: "explicit" },
      "42710",
    ],
    // jed's own: exactly one of function and engineKernel.
    [{ source: "small", target: "cents", context: "explicit" }, "22023"],
    [
      {
        source: "small",
        target: "cents",
        function: "f",
        engineKernel: "int16_to_int64",
        context: "explicit",
      },
      "22023",
    ],
  ] as const) {
    assert.equal(errOf(() => b.registerCast(c)).code(), want, JSON.stringify(c));
  }
  // A refused kernel cast leaves no function entry behind.
  const functions = (b as unknown as { contents: { functions: unknown[] } }).contents.functions;
  assert.equal(functions.length, 2);
});

// Every catalog operator row names its kernels (builtin-registration.md §7 step 6c item 1 (b)): a
// polymorphic row one whole-row kernel, a concrete row a kernel at each type tuple it runs at (the
// index is built with the tier's row kernels, which throws on a gap); and the lookup a resolver uses
// picks the row a bare NULL operand's sibling and the call's result select.
test("every operator row names its kernels, and the operator lookup picks the row", () => {
  const tier = builtinTier();
  const polymorphic = new Set([
    "any",
    "anyelement",
    "anyarray",
    "anycompatible",
    "anycompatiblearray",
    "anyrange",
    "anyenum",
  ]);
  for (const o of tier.operators) {
    if (o.kind === "function") continue;
    rowKernelAt(tier, o, []); // attaches the tier's row kernels
    const kernels = tier.rowKernels?.get(o) ?? [];
    assert.ok(kernels.length > 0, `operator ${o.name}(${o.argFamilies}) has no kernel`);
    if (o.argFamilies.some((f) => polymorphic.has(f))) {
      assert.ok(
        kernels.length === 1 && kernels[0]!.types === null,
        `polymorphic operator ${o.name}(${o.argFamilies}): want one whole-row kernel`,
      );
    }
  }
  const nul: ResolvedType = { kind: "null" };
  const rt = resolvedTypeOf;
  // The operator matcher's choice (builtin-registration.md §7 step 6c item 3), by its kernel: "" for
  // no operator, "ambiguous" for several equally good (PostgreSQL's oper_select_candidate).
  const cases: [string, ResolvedType, ResolvedType, string][] = [
    ["+", rt("i32"), rt("i32"), "int32_add"],
    ["+", rt("f32"), rt("f32"), "float_add"],
    ["=", rt("i16"), nul, "integer_eq"],
    ["=", UUID_RT, UUID_RT, "uuid_eq"],
    ["-", TIME_RT, nul, "time_sub"],
    ["+", nul, TIME_RT, "ambiguous"],
    ["+", INTERVAL_RT, nul, "interval_add"],
    ["*", INTERVAL_RT, nul, "interval_mul"],
    ["*", INTERVAL_RT, rt("i32"), "interval_mul"], // the i32 factor's implicit cast to f64
    ["-", TIMESTAMP_RT, nul, "timestamp_sub"],
    ["-", DATE_RT, nul, "date_sub"],
    ["+", DATE_RT, nul, "ambiguous"],
    ["=", nul, nul, "ambiguous"],
    ["+", rt("boolean"), rt("i32"), ""],
    ["+", rt("i16"), rt("i64"), "int64_add"], // a per-pair operator (int28pl) runs at its pair
  ];
  for (const [sym, a, b, want] of cases) {
    const ch = matchBinaryOperator(tier, sym, a, b);
    const got =
      ch === null ? "" : ch === AMBIGUOUS_OPERATOR ? "ambiguous" : (ch.fn.ekernel?.name ?? "?");
    assert.equal(got, want, `${rtName(a)} ${sym} ${rtName(b)}: ${got}, want ${want}`);
  }
  const neg = prefixOperatorFor(tier, "-", rt("i64"));
  assert.equal(neg?.fn.ekernel?.name, "int64_neg", "- i64");
});

// Every catalog window row binds a kernel at each of its call forms (builtin-registration.md §7 step
// 6c item 1 (c)), which gives the plan the window stage runs and the result type.
test("every window row binds a window kernel at each call form", () => {
  const tier = builtinTier();
  const arities: Record<string, number[]> = {
    none: [0],
    one: [1],
    value_n: [2],
    value_offset_default: [1, 2, 3],
  };
  for (const w of tier.windows) {
    const want = arities[w.args];
    assert.ok(want !== undefined, `window ${w.name}: unknown args shape ${w.args}`);
    for (const n of want) {
      const wk = windowKernelAt(tier, w, n);
      assert.ok(
        wk.kernel.window === true && wk.kernel.frameSensitive === w.frameSensitive,
        `window ${w.name}/${n}: kernel ${wk.kernel.name} is not a window kernel of the row's frame sensitivity`,
      );
    }
    assert.equal(tier.windowKernels?.get(w)?.length, want.length, `window ${w.name}: kernels`);
  }
  const text: ResolvedType = { kind: "text" };
  const cases: [string, number, WindowPlan, ResolvedType][] = [
    ["row_number", 0, "rowNumber", resolvedTypeOf("i64")],
    ["cume_dist", 0, "cumeDist", { kind: "float", ty: "f64" }],
    ["ntile", 1, "ntile", resolvedTypeOf("i64")],
    ["lag", 3, "lag", text],
    ["lead", 2, "lead", text],
    ["nth_value", 2, "nthValue", text],
    ["last_value", 1, "lastValue", text],
  ];
  for (const [name, arity, plan, res] of cases) {
    const wk = windowKernelAt(tier, tier.windowRows(name)[0]!, arity);
    const got = wk.result ?? text;
    assert.ok(
      wk.plan === plan && resolvedTypeEqual(got, res),
      `${name}/${arity}: plan ${wk.plan} result ${rtName(got)}, want ${plan} ${rtName(res)}`,
    );
  }
});

// Every catalog aggregate row binds an aggregate kernel at each of its argument types
// (builtin-registration.md §7 step 6c item 1 (c), §8 item 12 (a)), which gives the accumulator plan
// and the result type: a widening sum's per width, a float row's per width, a polymorphic row's from
// its argument.
test("every aggregate row binds an aggregate kernel", () => {
  const tier = builtinTier();
  for (const a of tier.aggregates) {
    const ks = aggregateKernelsOf(tier, a);
    assert.ok(ks.length > 0, `aggregate ${a.name} ${a.argFamilies.join(",")}: no kernel`);
    for (const k of ks) {
      assert.ok(
        k.kernel.aggregate === true,
        `aggregate ${a.name}: kernel ${k.kernel.name} is not an aggregate kernel`,
      );
    }
  }
  const row = (name: string, ...fams: string[]) => {
    const a = tier.aggregates.find(
      (d) =>
        d.name === name &&
        d.argFamilies.length === fams.length &&
        d.argFamilies.every((f, i) => f === fams[i]),
    );
    assert.ok(a !== undefined, `no aggregate row ${name} ${fams.join(",")}`);
    return a;
  };
  const i16 = resolvedTypeOf("i16");
  const i32 = resolvedTypeOf("i32");
  const i64 = resolvedTypeOf("i64");
  const dec: ResolvedType = { kind: "decimal" };
  const f32: ResolvedType = { kind: "float", ty: "f32" };
  const f64: ResolvedType = { kind: "float", ty: "f64" };
  const text: ResolvedType = { kind: "text" };
  const textArr: ResolvedType = { kind: "array", elem: text };
  const none: ResolvedType = { kind: "null" };
  const cases: [ReturnType<typeof row>, ResolvedType, AggPlan, ResolvedType, ScalarType?][] = [
    [row("count_star"), none, "countStar", i64],
    [row("count", "any"), text, "count", i64],
    [row("sum", "integer"), i16, "sumInt", i64],
    [row("sum", "integer"), i32, "sumInt", i64],
    [row("sum", "integer"), i64, "sumDecimal", dec],
    [row("sum", "float"), f32, "sumFloat", f32, "f32"],
    [row("sum", "float"), f64, "sumFloat", f64, "f64"],
    [row("avg", "integer"), i16, "avg", dec],
    [row("avg", "float"), f32, "avgFloat", f32, "f32"],
    [row("min", "any"), text, "min", text],
    [row("every", "boolean"), { kind: "bool" }, "boolAnd", { kind: "bool" }],
    [row("bit_xor", "integer"), i32, "bitXor", i32],
    [row("string_agg", "bytea", "bytea"), BYTEA_RT, "stringAgg", BYTEA_RT],
    [row("variance", "decimal"), dec, "varSamp", dec],
    [row("stddev", "float"), f32, "stddevSampFloat", f64],
    [row("regr_count", "numeric", "numeric"), i32, "regrCount", i64],
    [row("corr", "numeric", "numeric"), dec, "corr", f64],
    [row("array_agg", "any"), text, "arrayAgg", textArr],
    [row("array_agg", "any"), textArr, "arrayAggArray", textArr],
    [row("json_agg_strict", "any"), text, "jsonAgg", JSON_RT],
  ];
  for (const [a, arg, plan, res, width] of cases) {
    const [p, r, w] = bindAggregateKernel(aggregateKernelAt(tier, a, arg), arg);
    assert.ok(
      p === plan && resolvedTypeEqual(r, res) && w === width,
      `${a.name} ${a.argFamilies.join(",")} at ${rtName(arg)}: plan ${p} result ${rtName(r)} width ${w}, want ${plan} ${rtName(res)} ${width}`,
    );
  }
  const [, , , flags] = bindAggregateKernel(
    aggregateKernelAt(tier, row("json_agg_strict", "any"), text),
    text,
  );
  assert.deepEqual(flags, { asJson: true, strict: true });
});

// Every hand-resolved aggregate (no [[aggregate]] row) binds the aggregate kernel of its name whose
// slots admit the call's argument types (builtin-registration.md §7 step 6c item 1 (c)): a fraction
// and its array form, a numeric and an interval key, a VARIADIC "any" hypothetical row.
test("every hand-resolved aggregate binds the aggregate kernel its call's types admit", () => {
  const tier = builtinTier();
  const names = [
    "mode",
    "percentile_disc",
    "percentile_cont",
    "rank",
    "dense_rank",
    "percent_rank",
    "cume_dist",
    "json_object_agg",
    "jsonb_object_agg",
    "json_object_agg_unique",
    "jsonb_object_agg_unique",
  ];
  for (const name of names) {
    assert.ok(
      handAggregateKernels(tier, name).length > 0,
      `hand-resolved aggregate ${name}: no kernel`,
    );
  }
  assert.equal(tier.handAggregates?.size, names.length, "hand-resolved aggregates with kernels");
  const i32 = resolvedTypeOf("i32");
  const f64: ResolvedType = { kind: "float", ty: "f64" };
  const text: ResolvedType = { kind: "text" };
  const iv: ResolvedType = INTERVAL_RT;
  const dec: ResolvedType = { kind: "decimal" };
  const none: ResolvedType = { kind: "null" };
  const arr = (e: ResolvedType): ResolvedType => ({ kind: "array", elem: e });
  const cases: [string, ResolvedType[], ResolvedType, AggPlan, ResolvedType][] = [
    ["mode", [text], text, "mode", text],
    ["percentile_disc", [f64, text], text, "percentileDisc", text],
    ["percentile_disc", [arr(dec), text], text, "percentileDisc", arr(text)],
    ["percentile_disc", [f64, arr(text)], arr(text), "percentileDisc", arr(text)],
    ["percentile_disc", [arr(f64), arr(text)], arr(text), "percentileDisc", arr(arr(text))],
    ["percentile_cont", [i32, dec], dec, "percentileCont", f64],
    ["percentile_cont", [arr(f64), i32], i32, "percentileCont", arr(f64)],
    ["percentile_cont", [f64, iv], iv, "orderedSetContInterval", iv],
    ["percentile_cont", [arr(f64), iv], iv, "orderedSetContInterval", arr(iv)],
    ["rank", [i32, text, i32, text], none, "hypoRank", resolvedTypeOf("i64")],
    ["cume_dist", [i32, i32], none, "hypoCumeDist", f64],
    ["json_object_agg", [text, i32], text, "jsonObjectAgg", JSON_RT],
    ["jsonb_object_agg_unique", [text, i32], text, "jsonObjectAgg", JSONB_RT],
  ];
  for (const [name, args, at, plan, res] of cases) {
    const k = handAggregateKernel(tier, name, args);
    assert.ok(k !== null, `${name} ${args.length} args: no kernel`);
    const [p, r] = bindAggregateKernel(k, at);
    assert.ok(
      p === plan && resolvedTypeEqual(r, res),
      `${name} via ${k.kernel.name}: plan ${p} result ${rtName(r)}, want ${plan} ${rtName(res)}`,
    );
  }
  const unique = handAggregateKernel(tier, "jsonb_object_agg_unique", [text, i32]);
  assert.ok(unique?.acc.unique === true && unique.acc.json?.asJson === false);
  const noKernel: [string, ResolvedType[]][] = [
    ["percentile_cont", [f64, text]],
    ["percentile_disc", [text, text]],
    ["mode", [f64, text]],
    ["rank", [i32, i32, i32]],
  ];
  for (const [name, args] of noKernel) {
    const k = handAggregateKernel(tier, name, args);
    assert.equal(k, null, `${name} ${args.length} args: kernel ${k?.kernel.name}, want none`);
  }
});
