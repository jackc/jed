// The reserved operators (builtin-registration.md §7 step 6c item 3): every generated row is
// registered through registerHostOperator in order, naming a function of its kernel at its types; the
// comparison and pattern operators are closed (D8) and the rest open. Mirrors
// impl/go/reserved_operators_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  BYTEA_RT,
  CLOSED_OPERATORS,
  JSON_RT,
  JSONB_RT,
  JSONPATH_RT,
  DATE_RT,
  TIME_RT,
  TIMESTAMP_RT,
  TIMESTAMPTZ_RT,
  INTERVAL_RT,
  UUID_RT,
} from "../src/host_type.ts";
import { RESERVED_OPERATOR_ROWS } from "../src/kernels_gen.ts";
import {
  matchBinaryOperator,
  matchBinaryOperatorUncached,
  operatorFunctions,
  operatorRegistrations,
  operatorsSpelled,
} from "../src/reserved_operators.ts";
import { builtinTier } from "../src/reserved_tier.ts";
import { resolvedTypeOf, rtName } from "../src/scope.ts";
import type { ResolvedType } from "../src/executor.ts";
import type { ScalarType } from "../src/types.ts";

test("every reserved operator row registers through the public path, naming its kernel", () => {
  const tier = builtinTier();
  const ops = operatorRegistrations(tier);
  const fns = operatorFunctions(tier);
  assert.equal(ops.length, RESERVED_OPERATOR_ROWS.length);
  let closed = 0;
  ops.forEach((o, i) => {
    const row = RESERVED_OPERATOR_ROWS[i]!;
    assert.ok(o.reserved === true, `operator ${i} is not reserved`);
    assert.equal(o.symbol, row.symbol, `operator ${i}`);
    assert.equal(o.prefix === true, row.left === "", `operator ${i}: prefix`);
    const f = fns[o.fn]!;
    assert.equal(f.name, row.kernel, `operator ${row.symbol}(${row.left}, ${row.right})`);
    assert.equal(f.ekernel?.name, row.kernel, `operator ${row.symbol}(${row.left}, ${row.right})`);
    // A closed symbol's prefix form is open: a prefix `~` is not the regular-expression match.
    const wantClosed = row.left !== "" && CLOSED_OPERATORS.includes(row.symbol);
    assert.equal(o.closed === true, wantClosed, `operator ${row.symbol}: closed`);
    if (wantClosed) closed++;
    assert.ok(operatorsSpelled(tier, row.symbol).includes(i), `symbol ${row.symbol} not indexed`);
  });
  assert.ok(closed > 0 && closed < ops.length, `${closed} of ${ops.length} operators closed`);
});

// The matcher's memo restates the matcher's own answer: every reserved binary symbol over every pair
// of built-in scalar operand types, asked twice (the second answer read from the memo), answers as the
// uncached matcher does. Mirrors impl/go/reserved_operator_memo_test.go.
test("the operator memo agrees with the matcher", () => {
  const tier = builtinTier();
  const scalars: ScalarType[] = [
    "i16",
    "i32",
    "i64",
    "decimal",
    "f32",
    "f64",
    "boolean",
    "text",
    "bpchar",
  ];
  // uuid, bytea, json, jsonb, jsonpath, date, time, timestamp, timestamptz and interval have no scalar
  // member (builtin-registration.md §3.6 item 5): their entries.
  const types: ResolvedType[] = [
    ...scalars.map((s) => resolvedTypeOf(s)),
    UUID_RT,
    BYTEA_RT,
    JSON_RT,
    JSONB_RT,
    JSONPATH_RT,
    DATE_RT,
    TIME_RT,
    TIMESTAMP_RT,
    TIMESTAMPTZ_RT,
    INTERVAL_RT,
  ];
  const seen = new Set<string>();
  let asked = 0;
  for (const o of operatorRegistrations(tier)) {
    if (o.prefix === true || seen.has(o.symbol)) continue;
    seen.add(o.symbol);
    for (const lt of types) {
      for (const rt of types) {
        const want = matchBinaryOperatorUncached(tier, o.symbol, lt, rt);
        for (let pass = 0; pass < 2; pass++) {
          const got = matchBinaryOperator(tier, o.symbol, lt, rt);
          assert.deepEqual(got, want, `${rtName(lt)} ${o.symbol} ${rtName(rt)} (pass ${pass})`);
        }
        asked++;
      }
    }
  }
  assert.ok(asked > 1000, `${asked} operator questions`);
});
