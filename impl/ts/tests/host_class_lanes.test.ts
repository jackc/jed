// The host-API surface of host types of the float, decimal, interval and jsonb classes and of the
// stored range (spec/design/builtin-registration.md §7 step 6c item 6d; host-types.md §2.1), which the
// corpus cannot reach (CLAUDE.md §7): registration errors, value builders and readers, parameter
// binding, a typmod over a carried class and a host function's checked result. The SQL behavior is
// spec/conformance/suites/types/host_class_lanes_jed.test, the stored-range XX001
// storage/malformed_host_time_value_jed.test. Mirrors impl/go/host_class_lanes_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  createMemoryDatabase,
  type Database,
  EngineError,
  Environment,
  type HostTypeSpec,
  hostDecimal,
  hostDecimalValue,
  hostFloat,
  hostFloatValue,
  hostIntValue,
  hostInterval,
  hostIntervalValue,
  hostJsonb,
  hostJsonbValue,
  type Value,
} from "../src/lib.ts";
import { Decimal } from "../src/decimal.ts";
import { parseDecimalLiteral } from "../src/kernels.ts";
import { decimalValue, float64Value, intValue, render, textValue } from "../src/value.ts";

function stateOf(fn: () => unknown): string {
  try {
    fn();
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    throw e;
  }
  return "";
}

function degIn(s: string): number {
  const f = Number(s);
  if (s === "" || Number.isNaN(f)) throw new EngineError("invalid_text_representation", "bad deg");
  return f;
}

function degOut(f: number): string {
  return `${f}deg`;
}

function run(db: Database, sql: string, params: Value[] = []): string {
  const out: string[] = [];
  const rows = db.query(sql, params);
  try {
    for (const row of rows) out.push(row.map((v) => render(v)).join("|"));
  } finally {
    rows.close();
  }
  return out.join("; ");
}

test("class lanes: registration errors", () => {
  const b = Environment.builder();
  const decIn = (s: string): Decimal => parseDecimalLiteral(s);
  const decOut = (d: Decimal): string => d.render();
  const oneMod = (m: bigint[]): number => Number(m[0]!);
  const parenOut = (tm: number): string => `(${tm})`;
  const componentId = "c";
  // A JavaScript caller may pass any fields; the casts stand for one.
  const cases: [unknown, string][] = [
    // Input and output are required.
    [
      { name: "f1", componentId, class: "float64", output: degOut },
      "input and output are required",
    ],
    [{ name: "d1", componentId, class: "decimal", input: decIn }, "input and output are required"],
    // No session or typmod-aware input, no class rule on these classes.
    [
      {
        name: "f2",
        componentId,
        class: "float64",
        input: degIn,
        output: degOut,
        sessionInput: () => 1,
      },
      "a float64 class takes no session input",
    ],
    [
      {
        name: "f3",
        componentId,
        class: "float64",
        input: degIn,
        output: degOut,
        typmod: { in: oneMod, out: parenOut, apply: (f: number) => f, classOf: () => "int64" },
      },
      "a class rule needs an integer or bytes class",
    ],
    [
      {
        name: "f4",
        componentId,
        class: "interval",
        input: () => ({ months: 0, days: 0, micros: 0n }),
        output: () => "",
        typmod: { in: oneMod, out: parenOut, apply: (v: unknown) => v, input: () => 1 },
      },
      "a interval class takes no typmod input",
    ],
    // typmod_in, typmod_out and typmod_apply together.
    [
      {
        name: "f5",
        componentId,
        class: "float64",
        input: degIn,
        output: degOut,
        typmod: { in: oneMod },
      },
      "typmod_in, typmod_out and typmod_apply are required together",
    ],
    // A stored range is an integer class's, and a codec's own is not replaced.
    [
      {
        name: "f6",
        componentId,
        class: "float64",
        input: degIn,
        output: degOut,
        storedRange: () => true,
      },
      "a stored range needs an integer class",
    ],
    [
      { name: "t1", componentId, codec: "time_io", storedRange: () => true },
      "type codec time_io brings its own stored range",
    ],
  ];
  for (const [spec, msg] of cases) {
    let err: unknown = null;
    try {
      b.registerType(spec as HostTypeSpec);
    } catch (e) {
      err = e;
    }
    assert.ok(err instanceof EngineError, `${JSON.stringify(spec)}: no error`);
    assert.equal(err.code(), "22023", msg);
    assert.ok(err.message.includes(msg), `${err.message} lacks ${msg}`);
  }
  // An integer-class type takes a stored range.
  b.registerType({
    name: "small",
    componentId,
    class: "int64",
    input: (s: string) => BigInt(s),
    output: (n: bigint) => n.toString(),
    storedRange: (n: bigint) => n >= 0n,
  });
  // Only a bytes class takes its own GiST opclass; the float classes have the scalar `=` one.
  b.registerType({ name: "deg", componentId, class: "float64", input: degIn, output: degOut });
  assert.equal(
    stateOf(() =>
      b.registerGistOpclass("deg", {
        name: "deg_ops",
        leafKey: (x) => x,
        union: (x) => x,
        consistent: () => true,
      }),
    ),
    "0A000",
  );
  // A decimal-class type takes decimal values.
  b.registerType({ name: "amt0", componentId, class: "decimal", input: decIn, output: decOut });
});

// The stored range of an integer-class type: a value read from storage outside it is XX001, which
// the corpus reaches only through time_io (storage/malformed_host_time_value_jed.test).
test("class lanes: an integer type's stored range bounds what it reads", () => {
  const b = Environment.builder();
  // small's input admits any integer; its stored range only those ≥ 0.
  b.registerType({
    name: "small",
    componentId: "test/c",
    class: "int64",
    input: (s: string) => BigInt(s),
    output: (n: bigint) => n.toString(),
    storedRange: (n: bigint) => n >= 0n,
  });
  const db = createMemoryDatabase({ environment: b.build() });
  try {
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY, s small)");
    db.execute("INSERT INTO t VALUES (1, '5'), (2, '-5')");
    assert.equal(run(db, "SELECT s FROM t WHERE id = 1"), "5");
    assert.equal(
      stateOf(() => run(db, "SELECT s FROM t WHERE id = 2")),
      "XX001",
    );
  } finally {
    db.close();
  }
});

test("class lanes: values, binding, a typmod and a host function's result", () => {
  const b = Environment.builder();
  const componentId = "test/c";
  b.registerType({ name: "deg", componentId, class: "float64", input: degIn, output: degOut });
  b.registerType({ name: "deg32", componentId, class: "float32", input: degIn, output: degOut });
  b.registerType({ name: "amt", componentId, codec: "decimal_io" });
  b.registerType({ name: "dur", componentId, codec: "interval_io" });
  b.registerType({ name: "blobj", componentId, codec: "jsonb_io" });
  // rdeg(n) rounds to n decimals: a typmod over a float class.
  b.registerType({
    name: "rdeg",
    componentId,
    class: "float64",
    input: degIn,
    output: degOut,
    typmod: {
      in: (m: bigint[]) => Number(m[0]!),
      out: (tm: number) => `(${tm})`,
      apply: (f: number, tm: number) => {
        const p = 10 ** tm;
        return Math.round(f * p) / p;
      },
    },
  });
  // A host function returning a deg built by its name, and one returning a value of another class's
  // form (22000 at the call, the kernel's checked result).
  b.registerFunction({
    name: "warm",
    argTypes: ["deg"],
    result: "deg",
    kernel: (_ctx, a) => hostFloatValue("deg", hostFloat(a[0]!)! + 10),
  });
  b.registerFunction({
    name: "bad_deg",
    argTypes: ["deg"],
    result: "deg",
    kernel: () => hostDecimalValue("deg", parseDecimalLiteral("0")),
  });
  const db = createMemoryDatabase({ environment: b.build() });
  try {
    db.execute(
      "CREATE TABLE t (id i32 PRIMARY KEY, f deg, g deg32, a amt, d dur, j blobj, r rdeg(1))",
    );
    const one = parseDecimalLiteral("1.50");
    // A bound parameter: a value built by name, or text the input reads; a value in another class's
    // form is 22000; a value of another type 42804.
    const cases: [string, Value, string][] = [
      ["f", hostFloatValue("deg", 21.5), ""],
      ["f", hostFloatValue("deg", -3), ""],
      ["f", textValue("7.25"), ""],
      ["f", hostIntValue("deg", 1n), "22000"],
      ["f", hostFloatValue("deg32", 1), "42804"],
      ["f", float64Value(1), "42804"],
      ["g", hostFloatValue("deg32", 0.1), ""],
      ["a", hostDecimalValue("amt", one), ""],
      ["a", hostDecimalValue("amt", one), ""],
      ["a", hostFloatValue("amt", 1), "22000"],
      ["d", hostIntervalValue("dur", { months: 0, days: 2, micros: 0n }), ""],
      ["j", hostJsonbValue("blobj", { kind: "bool", value: true }), ""],
      ["r", hostFloatValue("rdeg", 1.26), ""],
    ];
    cases.forEach(([col, v, want], i) => {
      assert.equal(
        stateOf(() =>
          db.execute(`INSERT INTO t (id, ${col}) VALUES ($1, $2)`, [intValue(BigInt(i)), v]),
        ),
        want,
        `bind ${i} (${col})`,
      );
    });
    const got: string[] = [];
    const rows = db.query("SELECT f, g, a, d, j, r FROM t ORDER BY id");
    try {
      for (const row of rows) {
        row.forEach((v, i) => {
          if (v.kind === "null") return;
          assert.equal(v.kind, "host");
          let s: string;
          switch (i) {
            case 0:
            case 1:
            case 5: {
              const f = hostFloat(v);
              assert.notEqual(f, null, `column ${i}: no float`);
              s = String(f);
              break;
            }
            case 2:
              s = hostDecimal(v)!.render();
              break;
            case 3:
              s = `${hostInterval(v)!.days}d`;
              break;
            default:
              assert.equal(hostJsonb(v)?.kind, "bool");
              s = "jsonb";
          }
          // A carried value answers no other lane's reader.
          if (v.kind === "host") {
            assert.equal(v.int, undefined);
            assert.equal(v.body, undefined);
            assert.equal(v.bool, undefined);
            got.push(`${v.type}=${s}/${render(v)}`);
          }
        });
      }
    } finally {
      rows.close();
    }
    assert.equal(
      got.join(" "),
      "deg=21.5/21.5deg deg=-3/-3deg deg=7.25/7.25deg deg32=0.10000000149011612/0.10000000149011612deg " +
        "amt=1.50/1.50 amt=1.50/1.50 dur=2d/2 days blobj=jsonb/true rdeg=1.3/1.3deg",
    );
    assert.equal(hostFloat(float64Value(1)), null);
    assert.equal(hostDecimal(decimalValue(one)), null);
    // A host function's result built by name is bound to the declared type.
    assert.equal(run(db, "SELECT warm(f) FROM t WHERE id = 0"), "31.5deg");
    assert.equal(
      stateOf(() => run(db, "SELECT bad_deg(f) FROM t WHERE id = 0")),
      "22000",
    );
  } finally {
    db.close();
  }
});
