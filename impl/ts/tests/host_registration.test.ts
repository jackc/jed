// Registration rules of builtin-registration.md §7 step 0 that are host-API surface (CLAUDE.md §7):
// one kind per function name (D10), the reserved empty component (D5), and the volatility rule of a
// host call as a plan-time constant (§3.3 item 2). The resolution, EXPLAIN and collation halves are
// in the corpus (types/host_consistency_jed.test). Mirrors impl/go/host_registration_test.go.

import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { test } from "node:test";
import {
  EngineError,
  Environment,
  EnvironmentBuilder,
  type HostAggregateSpec,
  type HostFunctionSpec,
  type Volatility,
} from "../src/lib.ts";
import { isAggregateName, rexprIsConstant, type RExpr } from "../src/executor.ts";
import { builtinFuncKind } from "../src/host_aggregate.ts";
import { hostCallNode } from "../src/host_resolve.ts";
import { builtinTier } from "../src/reserved_tier.ts";
import type { Value } from "../src/value.ts";

function codeOf(fn: () => unknown): string {
  try {
    fn();
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    throw e;
  }
  return "";
}

const kernel = (_ctx: unknown, args: Value[]): Value => args[0]!;

function fn(name: string, extra: Partial<HostFunctionSpec> = {}): HostFunctionSpec {
  return { name, argTypes: ["i64"], result: "i64", kernel, ...extra };
}

function agg(name: string, extra: Partial<HostAggregateSpec> = {}): HostAggregateSpec {
  return {
    name,
    args: ["i64"],
    state: "i64",
    result: "i64",
    step: (_ctx, state) => state,
    ...extra,
  };
}

// A host scalar function may take a built-in scalar function's name (an overload), never an
// aggregate's, an ordered-set aggregate's, a window function's or a set-returning function's
// (42723); and one kind per name holds between host registrations too.
test("host function name kind", () => {
  const cases: [string, string][] = [
    ["count", "42723"], // a built-in aggregate
    ["sum", "42723"], // a built-in aggregate
    ["jsonb_object_agg", "42723"], // a hand-resolved built-in aggregate
    ["percentile_cont", "42723"], // an ordered-set aggregate
    ["row_number", "42723"], // a window function
    ["rank", "42723"], // a window (and hypothetical-set) function
    ["generate_series", "42723"], // a [[set_returning]] function
    ["json_to_recordset", "42723"], // a hand-resolved set-returning function
    ["jsonb_path_query_tz", "42723"], // a FROM-only set-returning function
    ["abs", ""], // a catalog scalar function: an overload
    ["lower", ""], // a dedicated resolver's name: an overload
    ["date_trunc", ""], // a hand-resolved scalar name: an overload
    ["json_to_record", ""], // a FROM-only record function: a scalar-kind name
    ["int4range", ""], // a range constructor: an overload
    ["no_such_builtin", ""], // a host-only name
  ];
  for (const [name, code] of cases) {
    assert.equal(
      codeOf(() => new EnvironmentBuilder().registerFunction(fn(name))),
      code,
      `registerFunction(${name})`,
    );
  }
  // A host aggregate may overload a built-in plain aggregate, never take another kind's name.
  const aggCases: [string, string][] = [
    ["sum", ""],
    ["jsonb_object_agg", ""],
    ["no_such_builtin", ""],
    ["abs", "42723"],
    ["lower", "42723"],
    ["mode", "42723"],
    ["lag", "42723"],
    ["unnest", "42723"],
    ["json_to_record", "42723"],
    ["jsonb_populate_record", "42723"],
    ["jsonb_path_query_tz", "42723"],
  ];
  for (const [name, code] of aggCases) {
    assert.equal(
      codeOf(() => new EnvironmentBuilder().registerAggregate(agg(name))),
      code,
      `registerAggregate(${name})`,
    );
  }
  // Between host registrations: the first fixes the kind, so a host function under a host
  // aggregate's name is 42723 (and the other way, host_aggregate.test.ts).
  const b = new EnvironmentBuilder().registerAggregate(agg("acc"));
  assert.equal(
    codeOf(() => b.registerFunction(fn("acc", { argTypes: ["text"], result: "text" }))),
    "42723",
    "function over a host aggregate",
  );
});

// jed's own catalog gives no name two kinds (D10), and every name a built-in data list holds has a
// kind.
test("built-in function kinds are disjoint", () => {
  const t = builtinTier();
  const names = new Set<string>();
  for (const a of t.aggregates) names.add(a.surface.toLowerCase());
  for (const w of t.windows) names.add(w.surface.toLowerCase());
  for (const d of t.setReturning) names.add(d.name);
  for (const o of t.operators) if (o.kind === "function") names.add(o.name);
  for (const n of t.handResolved) names.add(n);
  for (const n of names) {
    const kinds = [
      t.isWindowOnlyName(n),
      isAggregateName(t, n),
      t.isSetReturningName(n),
      t.isScalarFunc(n),
    ].filter((is) => is).length;
    assert.ok(kinds <= 1, `built-in name ${n} has ${kinds} kinds`);
    assert.notEqual(builtinFuncKind(t, n), "none", `built-in name ${n} has no kind`);
  }
  for (const n of t.handResolved) {
    if (t.names.get(n)?.handSet !== true) continue;
    assert.equal(builtinFuncKind(t, n), "setReturning", n);
  }
});

// The generated catalog rows are registerCatalogRows's input alone; every other reader asks a
// registry's reserved tier (builtin-registration.md §7 step 6a).
test("catalog rows read only through the registry", () => {
  const dir = join(import.meta.dirname, "..", "src");
  const rows = [
    "CATALOG_OPERATOR_ROWS",
    "CATALOG_AGGREGATE_ROWS",
    "CATALOG_SET_RETURNING_ROWS",
    "CATALOG_WINDOW_ROWS",
  ];
  for (const f of readdirSync(dir, { recursive: true, encoding: "utf8" })) {
    if (!f.endsWith(".ts") || f === "operators.ts") continue;
    const src = readFileSync(join(dir, f), "utf8");
    for (const name of rows) {
      assert.ok(
        !src.includes(name),
        `${f} reads ${name}; resolution reads the registry's reserved tier`,
      );
    }
  }
  // Every environment registers the one process-wide tier.
  assert.equal(new Environment().definitionBase().reservedTier(), builtinTier());
  const built = new EnvironmentBuilder().registerFunction(fn("f")).build();
  assert.equal(built.hostFunctions()!.reservedTier(), builtinTier());
  assert.equal(built.toBuilder().build().hostFunctions()!.reservedTier(), builtinTier());
});

// The empty component identity is reserved for jed's own registrations, so a host function or
// aggregate naming it is 22023, as a host type is.
test("host empty component rejected", () => {
  assert.equal(
    codeOf(() => new EnvironmentBuilder().registerFunction(fn("f", { componentId: "" }))),
    "22023",
    "function",
  );
  assert.equal(
    codeOf(() => new EnvironmentBuilder().registerAggregate(agg("a", { componentId: "" }))),
    "22023",
    "aggregate",
  );
  // A named component, or none, is accepted.
  new EnvironmentBuilder().registerFunction(fn("f", { componentId: "test/f" }));
  new EnvironmentBuilder().registerFunction(fn("f"));
});

// A host call of constant arguments is a plan-time constant unless declared volatile — the built-in
// rule (only a volatile built-in is excluded), so a stable host call is one too
// (builtin-registration.md §3.3 item 2).
test("host call plan-time constant by volatility", () => {
  const cases: [Volatility, boolean][] = [
    ["immutable", true],
    ["stable", true],
    ["volatile", false],
  ];
  for (const [v, want] of cases) {
    const env = new EnvironmentBuilder().registerFunction(fn("hf", { volatility: v })).build();
    const reg = env.hostFunctions()!;
    const param: RExpr = { kind: "param", index: 0 };
    const call = hostCallNode(reg, 0, "hf", [param], false).node;
    assert.equal(rexprIsConstant(call), want, `volatility ${v} over a parameter`);
    const col: RExpr = { kind: "column", index: 0 };
    const over = hostCallNode(reg, 0, "hf", [col], false).node;
    assert.equal(rexprIsConstant(over), false, `volatility ${v} over a column`);
  }
});
