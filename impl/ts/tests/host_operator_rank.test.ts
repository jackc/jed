// D1 items 2–3 for operators (builtin-registration.md §7 step 6c item 3): a host operand that both a
// host operator (by coercing the other operand) and the reserved operators (through its implicit cast
// into a built-in type, extensibility.md §4.2.2 step 3) take is ranked by the coercion pass over both,
// the cheaper winning and a tie going to the reserved tier; an exact host match takes the call before
// any coercion. Mirrors impl/go/host_operator_rank_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import { createMemoryDatabase, Environment } from "../src/lib.ts";
import { intValue, render, textValue } from "../src/value.ts";

test("host operators are ranked with the reserved operators", () => {
  const cases: [number, string, string][] = [
    // dual + 2.5: the host +(dual, f64) costs decimal → f64 (4); the reserved i64 + decimal costs
    // the cast dual → i64 plus i64 → decimal (3).
    [1, "SELECT d + 2.5 FROM m", "9.5"], // a tie (1 + 3 = 4): the reserved tier
    [2, "SELECT d + 2.5 FROM m", "host"], // host: 4 < 2 + 3
    // dual + i32: the host costs i32 → f64 (4), the reserved the cast alone: the reserved.
    [2, "SELECT d + CAST(2 AS i32) FROM m", "9"],
    [1, "SELECT d + 2.5::f64 FROM m", "host"], // an exact host match
  ];
  for (const [castCost, sql, want] of cases) {
    const b = Environment.builder();
    b.registerType({
      name: "dual",
      componentId: "test/dual",
      class: "int64",
      input: (text: string): bigint => BigInt(text.startsWith("$") ? text.slice(1) : text),
      output: (v: bigint): string => `$${v}`,
    });
    b.registerFunction({
      name: "dual_i64",
      argTypes: ["dual"],
      result: "i64",
      kernel: (_ctx, a) => {
        const v = a[0]!;
        return intValue(v.kind === "host" && v.int !== undefined ? v.int : 0n);
      },
      volatility: "immutable",
      componentId: "test/dual_i64",
    });
    b.registerCast({
      source: "dual",
      target: "i64",
      function: "dual_i64",
      context: "implicit",
      cost: castCost,
    });
    b.registerFunction({
      name: "dual_plus_f64",
      argTypes: ["dual", "f64"],
      result: "text",
      kernel: () => textValue("host"),
      volatility: "immutable",
      componentId: "test/dual_plus_f64",
    });
    b.registerOperator({ symbol: "+", function: "dual_plus_f64", left: "dual", right: "f64" });
    const db = createMemoryDatabase({ environment: b.build() });
    try {
      db.execute("CREATE TABLE m (id i32 PRIMARY KEY, d dual)");
      db.execute("INSERT INTO m VALUES (1, '$7')");
      const got = [...db.query(sql)].map((r) => render(r[0]!)).join(",");
      assert.equal(got, want, `cast cost ${castCost}: ${sql}`);
    } finally {
      db.close();
    }
  }
});

// The cost a built-in operator chosen without the operator matcher reports (resolveBinaryWithHosts's
// ranking, D1 item 2): jsonb `-` is the delete operator, chosen by its left operand's type alone, so it
// costs 0 — a host `-(jsonb, decimal)` reaching `jsonb - i32` by coercion never takes the call. Before
// the fix the cost the nested `1.5::decimal + 1.0::f64` left behind (decimal → f64, 4) outranked the
// host operator's i32 → decimal.
test("jsonb - ranks at no cost", () => {
  const b = Environment.builder();
  b.registerFunction({
    name: "jb_minus_dec",
    argTypes: ["jsonb", "decimal"],
    result: "text",
    kernel: () => textValue("host"),
    volatility: "immutable",
  });
  b.registerOperator({ symbol: "-", function: "jb_minus_dec", left: "jsonb", right: "decimal" });
  const db = createMemoryDatabase({ environment: b.build() });
  try {
    for (const [sql, want] of [
      ["SELECT '[1, 2, 3, 4]'::jsonb - CAST(1.5::decimal + 1.0::f64 AS i32)", "[1, 2, 3]"],
      ["SELECT '[1, 2, 3, 4]'::jsonb - 2", "[1, 2, 4]"],
      ["SELECT '[1, 2, 3, 4]'::jsonb - 2.5", "host"],
    ] as const) {
      const got = [...db.query(sql)].map((r) => render(r[0]!)).join(",");
      assert.equal(got, want, sql);
    }
  } finally {
    db.close();
  }
});
