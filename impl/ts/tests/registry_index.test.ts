// The host registry's name indexes (builtin-registration.md §7 step 6c item 2): a registry's
// functions and aggregates by name and its operators by symbol hold exactly the registrations of
// each, in registration order, on the environment's registry and on a database's view with its
// definitions. Mirrors impl/go/registry_index_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import type { HostFunctions } from "../src/extension.ts";
import { EnvironmentBuilder, type HostKernel, type Value } from "../src/lib.ts";

test("a registry's name indexes hold each name's registrations in order", () => {
  const kernel: HostKernel = (_ctx, args: Value[]) => args[0]!;
  const b = new EnvironmentBuilder();
  for (const [name, args, result] of [
    ["ix_f", ["i64"], "i64"],
    ["ix_g", ["text"], "text"],
    ["ix_f", ["text"], "text"],
    ["ix_f", ["i64", "i64"], "i64"],
  ] as const) {
    b.registerFunction({
      name,
      argTypes: [...args],
      result,
      kernel,
      volatility: "immutable",
    });
  }
  b.registerOperator({ symbol: "<#>", function: "ix_f", left: "i64", right: "i64" });
  b.registerAggregate({
    name: "ix_agg",
    args: ["i64"],
    state: "i64",
    result: "i64",
    step: (_ctx, state) => state,
  });
  const reg = b.build().hostFunctions()!;
  const check = (r: HostFunctions): void => {
    for (const name of ["ix_f", "ix_g", "ix_none", "ix_agg"]) {
      const fns: number[] = [];
      r.entries().forEach((f, i) => {
        if (f.name === name) fns.push(i);
      });
      const aggs: number[] = [];
      r.aggregates.forEach((a, i) => {
        if (a.name === name) aggs.push(i);
      });
      assert.deepEqual([...r.functionsNamed(name)], fns, `functionsNamed(${name})`);
      assert.deepEqual([...r.aggregatesNamed(name)], aggs, `aggregatesNamed(${name})`);
    }
    const ops: number[] = [];
    r.operators.forEach((o, i) => {
      if (o.symbol === "<#>") ops.push(i);
    });
    assert.ok(ops.length > 0);
    assert.deepEqual([...r.operatorsSpelled("<#>")], ops, "operatorsSpelled(<#>)");
  };
  check(reg);
  assert.equal(reg.functionsNamed("ix_f").length, 3, "three overloads of ix_f");
  // A database's view: its definitions after the preloaded functions, and its operators and
  // aggregates after the preloaded ones, each re-indexed.
  const def = reg.functionAt(reg.functionsNamed("ix_g")[0]!);
  const view = reg.withDefinitions([def]).withBoundDefinitions({
    operators: [...reg.operators, reg.operators[0]!],
    aggregates: [...reg.aggregates, reg.aggregates[0]!],
    casts: reg.casts,
    catalogCasts: [],
  });
  check(view);
  assert.equal(view.functionsNamed("ix_g").length, 2, "ix_g and its definition");
  assert.equal(view.aggregatesNamed("ix_agg").length, 2);
  assert.equal(view.operatorsSpelled("<#>").length, 2);
  // The environment's own registry is unchanged.
  check(reg);
  assert.equal(reg.functionsNamed("ix_g").length, 1);
});
