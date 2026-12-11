// A host operand of a built-in operator and a host argument of a built-in aggregate converted
// through an implicit cast into the operand's (argument's) family (spec/design/host-types.md §5.2,
// extensibility.md §4.2.2 step 3): what the corpus (types/host_operator_slot_jed.test, over the
// layouts extension's label → text) cannot reach — a cast into a numeric family (the arithmetic,
// unary minus, sum), the family choosing among two casts, two casts into one family admitting
// neither, and a string literal the host type's input rejects. Mirrors
// impl/go/host_operator_slot_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import { createMemoryDatabase, EngineError, Environment } from "../src/lib.ts";
import { intValue, render, textValue, type Value } from "../src/value.ts";

// operatorSlotEnv registers three int64-class host types: amt with an implicit cast to i64, dual
// with implicit casts to i64 and text, and twin with implicit casts to i32 and i64.
function operatorSlotEnv(): Environment {
  const b = Environment.builder();
  const input = (text: string): bigint => BigInt(text.startsWith("$") ? text.slice(1) : text);
  const output = (v: bigint): string => `$${v}`;
  for (const name of ["amt", "dual", "twin"]) {
    b.registerType({ name, componentId: `test/${name}`, class: "int64", input, output });
  }
  const casts: [string, string, string][] = [
    ["amt_i64", "amt", "i64"],
    ["dual_i64", "dual", "i64"],
    ["dual_text", "dual", "text"],
    ["twin_i32", "twin", "i32"],
    ["twin_i64", "twin", "i64"],
  ];
  for (const [fn, src, dst] of casts) {
    b.registerFunction({
      name: fn,
      argTypes: [src],
      result: dst,
      kernel: (_ctx, a) => {
        const v = a[0]!;
        const n = v.kind === "host" && v.int !== undefined ? v.int : 0n;
        return dst === "text" ? textValue(n.toString()) : intValue(n);
      },
      volatility: "immutable",
      componentId: `test/${fn}`,
    });
    b.registerCast({ source: src, target: dst, function: fn, context: "implicit" });
  }
  return b.build();
}

function show(v: Value): string {
  return v.kind === "null" ? "NULL" : render(v);
}

test("host operand conversion", () => {
  const db = createMemoryDatabase({ environment: operatorSlotEnv() });
  try {
    db.execute("CREATE TABLE m (id i32 PRIMARY KEY, a amt, d dual, w twin)");
    db.execute(
      "INSERT INTO m VALUES (1, '$5', '$7', '$9'), (2, NULL, NULL, NULL), (3, '$-2', '$3', '$1')",
    );
    const cases: { sql: string; want?: string; state?: string }[] = [
      // amt → i64 reaches the arithmetic families: + - * / %, unary minus, and the integer
      // aggregates convert.
      { sql: "SELECT a + 1, a * a, -a, 10 - a FROM m WHERE id = 1", want: "6|25|-5|5" },
      { sql: "SELECT sum(a), max(a), count(DISTINCT a) FROM m", want: "3|$5|2" },
      { sql: "SELECT string_agg(a, ',') FROM m", state: "42883" },
      // dual reaches i64 and text: + takes the integer family's, || the text family's.
      { sql: "SELECT d + 1, d || d FROM m WHERE id = 1", want: "8|77" },
      // A string literal dual's input rejects is read as text once d converts.
      { sql: "SELECT d LIKE '7%', d ~ '^7' FROM m WHERE id = 1", want: "true|true" },
      { sql: "SELECT string_agg(d, ',' ORDER BY id), sum(d) FROM m", want: "7,3|10" },
      // twin reaches i32 and i64, two types of the integer family: neither is chosen.
      { sql: "SELECT w + 1 FROM m", state: "42883" },
      { sql: "SELECT -w FROM m", state: "42883" },
      // An aggregate registered per type, as abs: twin reaches sum(i32) and sum(i64) alike,
      // 42725 (builtin-registration.md §8 item 20 (a)).
      { sql: "SELECT sum(w) FROM m", state: "42725" },
      // One implicit cast to a statistics aggregate's (f64, f64), as sin(amt) is: amt → i64 does
      // not reach f64 (§8 items 15 and 20).
      { sql: "SELECT corr(a, 1.5) FROM m", state: "42883" },
      { sql: "SELECT sin(a) FROM m", state: "42883" },
      // Each argument one implicit cast to text: bpchar → text, dual → text.
      { sql: "SELECT string_agg(CAST(d AS text)::char(2), d ORDER BY id) FROM m", want: "733" },
      // With no cast into text, the literal's input error stands.
      { sql: "SELECT w LIKE '1%' FROM m", state: "22P02" },
      // A comparison keeps its own rule: amt and i64 reconcile through amt → i64.
      { sql: "SELECT a = 5 FROM m WHERE id = 1", want: "true" },
      // A resolver-routed function (host-types.md §5.2 "A resolver-routed function's argument")
      // retries with amt → i64 once the call as written declines.
      {
        sql: "SELECT gcd(a, 15), lcm(a, 3), mod(a, 3), width_bucket(a, 0, 10, 5) FROM m WHERE id = 1",
        want: "5|15|2|3",
      },
      // div's rows register as signatures (builtin-registration.md §7 step 6c item 4): a host
      // argument reaches its decimal slot by one implicit cast or not at all, as for any function
      // (and PostgreSQL's can_coerce_type); amt → i64 → decimal is two.
      { sql: "SELECT div(a, 2) FROM m WHERE id = 1", state: "42883" },
      { sql: "SELECT gcd(a, 15) FROM m WHERE id = 2", want: "NULL" },
      {
        sql: "SELECT count(*) FROM m, LATERAL generate_series(1, m.a) g WHERE m.id = 1",
        want: "5",
      },
      // With no catalog rows every built-in type is gcd's family, so dual's two casts admit
      // neither; generate_series's rows name the integer family, which only dual → i64 reaches.
      { sql: "SELECT gcd(d, 14) FROM m", state: "42883" },
      {
        sql: "SELECT count(*) FROM m, LATERAL generate_series(1, m.d) g WHERE m.id = 1",
        want: "7",
      },
      { sql: "SELECT gcd(w, 3) FROM m", state: "42883" },
    ];
    for (const c of cases) {
      let got: string | null = null;
      let state: string | null = null;
      try {
        got = [...db.query(c.sql)].map((r) => r.map(show).join("|")).join(";");
      } catch (err) {
        if (!(err instanceof EngineError)) throw err;
        state = err.code();
      }
      if (c.state !== undefined) {
        assert.equal(state, c.state, c.sql);
        continue;
      }
      assert.equal(state, null, c.sql);
      assert.equal(got, c.want, c.sql);
    }
  } finally {
    db.close();
  }
});
