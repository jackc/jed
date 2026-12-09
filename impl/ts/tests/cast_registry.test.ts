// The cast registry (spec/design/layout-classes.md §13.9): casts.toml's rows as every environment's
// preloaded entries, held equal to what the engine admits over every pair of built-in scalar types in
// every context, and a registered cast an entry of the same registry. Mirrors
// impl/go/cast_registry_test.go.
import assert from "node:assert/strict";
import { test } from "node:test";
import { castAppliesIn } from "../src/cast_registry.ts";
import { lookupCast } from "../src/extension.ts";
import type { HostSig } from "../src/host_type.ts";
import { createMemoryDatabase, Environment, EngineError } from "../src/lib.ts";
import { scalarTypeFromName } from "../src/types.ts";
import { decimalValue } from "../src/value.ts";
import { Decimal } from "../src/decimal.ts";
import { queryOutcome } from "./util.ts";

// BUILTIN_CAST_TYPES is every built-in scalar type: the preloaded types the registry's preloaded
// entries name.
const BUILTIN_CAST_TYPES = [
  "i16",
  "i32",
  "i64",
  "decimal",
  "f32",
  "f64",
  "boolean",
  "text",
  "bpchar",
  "bytea",
  "uuid",
  "timestamp",
  "timestamptz",
  "date",
  "time",
  "interval",
  "json",
  "jsonb",
  "jsonpath",
];

function sig(name: string): HostSig {
  const s = scalarTypeFromName(name);
  if (s === undefined) throw new Error(`unknown type ${name}`);
  return s;
}

// §13.9 item 3: over every ordered pair of built-in scalar types, the cast the engine admits in each
// context is exactly the registry's preloaded entry. Explicit is CAST of a non-literal operand;
// assignment is a store, by INSERT … SELECT and by UPDATE (both must agree); implicit is unification, a
// CASE in either arm order whose result is the target (the conversion the implicit sites make without a
// written cast). A jsonpath target has no column, so it has no store to probe; casts.toml lists no
// assignment cast to it.
test("the cast registry matches the engine", () => {
  let cols = "";
  for (const n of BUILTIN_CAST_TYPES) if (n !== "jsonpath") cols += `, c_${n} ${n}`;
  const s = createMemoryDatabase().session();
  s.execute(`CREATE TABLE t (id i32 PRIMARY KEY${cols})`);
  const operand = (n: string): string => (n === "jsonpath" ? "(c_text::jsonpath)" : `c_${n}`);
  const admits = (sql: string): boolean => {
    try {
      queryOutcome(s, sql);
      return true;
    } catch (e) {
      if (e instanceof EngineError) return false;
      throw e;
    }
  };
  // An environment with a registry (one host function, no casts): its entries are the preloaded ones.
  const reg = Environment.builder()
    .registerFunction({ name: "f", argTypes: ["i32"], result: "i32", kernel: (_ctx, a) => a[0]! })
    .build()
    .hostFunctions();
  assert.notEqual(reg, null);
  let pairs = 0;
  for (const a of BUILTIN_CAST_TYPES) {
    for (const b of BUILTIN_CAST_TYPES) {
      if (a === b) continue;
      pairs++;
      const entry = lookupCast(null, sig(a), sig(b));
      assert.ok(entry === null || entry.host === null, `${a} -> ${b}: a registered entry`);
      assert.deepEqual(
        lookupCast(reg, sig(a), sig(b)),
        entry,
        `${a} -> ${b}: the environment's registry and the preloaded entries disagree`,
      );
      const want = (ctx: "explicit" | "assignment" | "implicit"): boolean =>
        entry !== null && castAppliesIn(entry, ctx);

      assert.equal(
        admits(`SELECT CAST(${operand(a)} AS ${b}) FROM t`),
        want("explicit"),
        `${a} -> ${b} explicit`,
      );
      if (b !== "jsonpath") {
        const ins = admits(`INSERT INTO t (id, c_${b}) SELECT 1, ${operand(a)} FROM t`);
        const upd = admits(`UPDATE t SET c_${b} = ${operand(a)}`);
        assert.equal(ins, want("assignment"), `${a} -> ${b} assignment: INSERT … SELECT`);
        assert.equal(upd, want("assignment"), `${a} -> ${b} assignment: UPDATE`);
      } else {
        assert.equal(want("assignment"), false, `${a} -> jsonpath: an assignment entry`);
      }
      let implicit = false;
      for (const q of [
        `SELECT CASE WHEN id = 1 THEN ${operand(a)} ELSE ${operand(b)} END FROM t`,
        `SELECT CASE WHEN id = 1 THEN ${operand(b)} ELSE ${operand(a)} END FROM t`,
      ]) {
        try {
          const out = queryOutcome(s, q);
          if (out.kind === "query" && out.columnTypes[0] === sig(b)) implicit = true;
        } catch (e) {
          if (!(e instanceof EngineError)) throw e;
        }
      }
      assert.equal(implicit, want("implicit"), `${a} -> ${b} implicit`);
    }
  }
  assert.equal(pairs, 342);
});

// A registered cast is an entry of the same registry, beside the preloaded ones, and a registered cast
// between two built-in types marks its target for the explicit cast's probe.
test("the cast registry holds registered casts", () => {
  const reg = Environment.builder()
    .registerFunction({
      name: "b2d",
      argTypes: ["bool"],
      result: "decimal",
      kernel: () => decimalValue(Decimal.fromBigInt(0n)),
    })
    .registerCast({ source: "boolean", target: "numeric", function: "b2d", context: "explicit" })
    .build()
    .hostFunctions()!;
  const e = reg.lookupCast("boolean", "decimal");
  assert.ok(e !== null && e.host !== null && e.context === "explicit");
  assert.equal(reg.functionAt(e.host.fn).name, "b2d");
  const p = reg.lookupCast("i16", "i32");
  assert.ok(p !== null && p.host === null && p.context === "implicit");
  assert.equal(reg.castsBuiltinInto("decimal"), true);
  assert.equal(reg.castsBuiltinInto("boolean"), false);
  const plain = Environment.builder()
    .registerFunction({ name: "f", argTypes: ["i32"], result: "i32", kernel: (_ctx, a) => a[0]! })
    .build()
    .hostFunctions()!;
  assert.equal(plain.castsBetweenBuiltins(), false);
});
