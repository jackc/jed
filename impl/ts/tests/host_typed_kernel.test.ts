// Typed kernels, prepare hooks and VARIADIC "any" (builtin-registration.md §3.2 items 3–4, §3.1
// item 4; extensibility.md §4.2.8): what the corpus (types/host_typed_kernels_jed.test) cannot
// express — the registration's rejections, the TypeInfo surface itself, a prepare hook's run count,
// constants and refused context methods, and the kernel call's allocation. Mirrors
// impl/go/host_typed_kernel_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import { Meter } from "../src/cost.ts";
import type { HostContext } from "../src/host_context.ts";
import { HostPrepared } from "../src/host_prepare.ts";
import { UNKNOWN_TYPE_INFO } from "../src/host_typeinfo.ts";
import {
  createMemoryDatabase,
  EngineError,
  Environment,
  EnvironmentBuilder,
  type HostFunctionSpec,
  type HostKernel,
  type TypeInfo,
} from "../src/lib.ts";
import type { Session } from "../src/shared.ts";
import { boolValue, intValue, render, textValue, type Value } from "../src/value.ts";
import { queryOutcome } from "./util.ts";

// typeKernel renders each argument's type name, joined by ',', then "->" and the result type's.
const typeKernel: HostKernel = (ctx) => {
  const parts: string[] = [];
  for (let i = 0; i < ctx.numArgs(); i++) parts.push(ctx.argType(i).name());
  return textValue(`${parts.join(",")}->${ctx.resultType().name()}`);
};

function fn(
  name: string,
  argTypes: string[],
  result: string,
  extra: Partial<HostFunctionSpec> = {},
  kernel: HostKernel = typeKernel,
): HostFunctionSpec {
  return { name, argTypes, result, kernel, ...extra };
}

function envWith(...specs: HostFunctionSpec[]): Environment {
  const b = Environment.builder();
  for (const s of specs) b.registerFunction(s);
  return b.build();
}

function dbExt(environment: Environment, ...setup: string[]): Session {
  const s = createMemoryDatabase({ environment }).session();
  for (const sql of setup) queryOutcome(s, sql);
  return s;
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

function rowsOf(s: Session, sql: string, ...params: Value[]): Value[][] {
  const o = queryOutcome(s, sql, params);
  if (o.kind !== "query") throw new Error(`expected a query result for ${sql}`);
  return o.rows;
}

// oneVal is the single value sql returns with params bound, rendered.
function oneVal(s: Session, sql: string, ...params: Value[]): string {
  const rows = rowsOf(s, sql, ...params);
  if (rows.length !== 1) throw new Error(`expected one row for ${sql}`);
  return render(rows[0]![0]!);
}

function costOf(s: Session, sql: string): bigint {
  return queryOutcome(s, sql).cost;
}

test("typed kernel registration errors", () => {
  const prep = (): unknown => undefined;
  const cases: [HostFunctionSpec, string, string][] = [
    [fn("f", ["any"], "any"), "42P13", '"any"'],
    [fn("f", ["any"], "same_as_input", { variadic: true }), "42P13", "VARIADIC"],
    [fn("f", ["any"], "text", { defaults: [intValue(1n)] }), "0A000", "any"],
    [
      {
        name: "f",
        argTypes: ["i64", "i64"],
        result: "i64",
        engineKernel: "int64_add",
        prepare: prep,
      },
      "22023",
      "prepare",
    ],
  ];
  for (const [spec, code, message] of cases) {
    const e = errOf(() => new EnvironmentBuilder().registerFunction(spec));
    assert.equal(e.code(), code, `${spec.name}(${spec.argTypes}): ${e.message}`);
    assert.ok(e.message.includes(message), `${e.message} lacks ${message}`);
  }
  // "any" is a pseudo-type's name, which no host type may take.
  const t = errOf(() =>
    new EnvironmentBuilder().registerType({
      name: "any",
      componentId: "x",
      input: (s) => new TextEncoder().encode(s),
      output: (b) => new TextDecoder().decode(b),
    }),
  );
  assert.equal(t.code(), "42710");
  // A registered cast's function runs per value with no call to prepare.
  const b = new EnvironmentBuilder();
  b.registerType({
    name: "money",
    componentId: "test/money",
    class: "int64",
    input: (text: string): bigint => BigInt(text.replace(/^\$/, "")),
    output: (v: bigint): string => `$${v}`,
  });
  b.registerFunction(fn("to_text", ["money"], "text", { prepare: prep }));
  const c = errOf(() =>
    b.registerCast({ source: "money", target: "text", function: "to_text", context: "explicit" }),
  );
  assert.equal(c.code(), "0A000");
});

// The TypeInfo surface: kinds, names, containers and component identities, as a kernel reads them.
test("TypeInfo describes call types", () => {
  let got: TypeInfo = UNKNOWN_TYPE_INFO;
  const capture: HostKernel = (ctx) => {
    got = ctx.argType(0);
    return textValue("");
  };
  const s = dbExt(
    envWith(fn("cap", ["anyelement"], "text", { strict: false }, capture)),
    "CREATE TYPE mood AS ENUM ('sad', 'ok')",
    "CREATE TYPE pt AS (x i32, tags text[])",
  );
  oneVal(s, "SELECT cap(ROW(1, ARRAY['a'])::pt)");
  assert.equal(got.kind(), "composite");
  assert.equal(got.name(), "pt");
  assert.equal(got.numFields(), 2);
  assert.equal(got.componentId(), "");
  assert.equal(got.fieldName(1), "tags");
  assert.equal(got.fieldType(1).kind(), "array");
  assert.equal(got.fieldType(1).elem().name(), "text");
  assert.throws(() => got.fieldName(2), RangeError);
  oneVal(s, "SELECT cap('ok'::mood)");
  assert.equal(got.kind(), "enum");
  assert.equal(got.numLabels(), 2);
  assert.equal(got.label(0), "sad");
  assert.equal(got.label(1), "ok");
  oneVal(s, "SELECT cap(i64range(1, 2))");
  assert.equal(got.kind(), "range");
  assert.equal(got.name(), "i64range");
  assert.equal(got.elem().name(), "i64");
  oneVal(s, "SELECT cap('x'::text)");
  assert.equal(got.kind(), "scalar");
  assert.equal(got.elem().kind(), "unknown");
  assert.equal(got.numFields(), 0);
  assert.equal(got.numLabels(), 0);
  // A preloaded type is jed's own: the reserved component.
  oneVal(s, "SELECT cap('a0eebc99-9c0b-4ef8-bb6d-6bb9bd380a11'::uuid)");
  assert.equal(got.name(), "uuid");
  assert.equal(got.componentId(), "");
  // The unknown TypeInfo describes no type.
  assert.equal(UNKNOWN_TYPE_INFO.kind(), "unknown");
  assert.equal(UNKNOWN_TYPE_INFO.name(), "unknown");
  assert.equal(UNKNOWN_TYPE_INFO.elem().kind(), "unknown");
  // A concrete function's types are its declared ones.
  const s2 = dbExt(envWith(fn("ty", ["i32", "text[]"], "text")));
  assert.equal(oneVal(s2, "SELECT ty(1, ARRAY['a'])"), "i32,text[]->text");
});

// A VARIADIC "any" kernel receives each spread argument as its own, of its own type, and the VARIADIC
// keyword's array as one argument with variadic() reporting it.
test('VARIADIC "any" kernel arguments', () => {
  let variadic = false;
  const k: HostKernel = (ctx, args) => {
    variadic = ctx.variadic();
    assert.equal(args.length, ctx.numArgs());
    return typeKernel(ctx, args);
  };
  const s = dbExt(
    envWith(
      fn("va", ["i64", "any"], "text", { variadic: true, strict: false }, k),
      fn("one", ["any", "i64"], "text", { strict: false }, k),
    ),
  );
  for (const [sql, want] of [
    ["SELECT va(1, 'x', 2.5, true, NULL::i16)", "i64,text,decimal,boolean,i16->text"],
    ["SELECT va(1, 2)", "i64,i64->text"],
    ["SELECT va(1, VARIADIC ARRAY[1.5])", "i64,decimal[]->text"],
    // A non-variadic "any" slot, before a concrete one.
    ["SELECT one(ARRAY[true], 3)", "boolean[],i64->text"],
  ] as const) {
    assert.equal(oneVal(s, sql), want, sql);
    assert.equal(variadic, sql.includes("VARIADIC"), sql);
  }
  // A typed bind parameter keeps its type; an untyped one stays undetermined.
  assert.equal(oneVal(s, "SELECT va(1, $1::i32)", intValue(4n)), "i64,i32->text");
  assert.equal(errOf(() => rowsOf(s, "SELECT va(1, $1)", intValue(4n))).code(), "42P18");
  // same_as_input returns a non-variadic "any" argument's own type.
  const s2 = dbExt(envWith(fn("echo", ["any"], "same_as_input", {}, (_ctx, a) => a[0]!)));
  assert.equal(oneVal(s2, "SELECT echo(ARRAY[2, 3])"), "{2,3}");
});

// A prepare hook runs once per statement execution — never shared through the plan cache, so a
// prepared statement runs it on every execution — with the call's constant arguments, a column or
// bind parameter absent.
test("a prepare hook runs once per execution", () => {
  let runs = 0;
  const prepare = (ctx: HostContext): unknown => {
    runs++;
    const consts: string[] = [];
    for (let i = 0; i < ctx.numArgs(); i++) {
      const v = ctx.constArg(i);
      consts.push(v === undefined ? "?" : render(v));
    }
    return consts.join("/");
  };
  const kernel: HostKernel = (ctx) => {
    assert.equal(ctx.constArg(0), undefined, "constArg reported a constant in a kernel call");
    return textValue(ctx.prepared() as string);
  };
  const s = dbExt(
    envWith(
      fn("pf", ["text", "i32", "i64"], "text", { defaults: [intValue(9n)], prepare }, kernel),
    ),
    "CREATE TABLE t (id i32 PRIMARY KEY)",
    "INSERT INTO t VALUES (1), (2), (3)",
  );
  const rows = rowsOf(s, "SELECT pf('a'::text, id) FROM t");
  assert.equal(runs, 1);
  assert.equal(rows.length, 3);
  assert.equal(render(rows[2]![0]!), "a/?/9");
  // The constant is converted to the parameter's type: an i64 literal into the i32 slot.
  assert.equal(oneVal(s, "SELECT pf($1, 7)", textValue("p")), "?/7/9");
  assert.equal(runs, 2);
  const st = s.prepare("SELECT pf('b', id) FROM t WHERE id = 1");
  const before = runs;
  for (let i = 0; i < 2; i++) st.all();
  assert.ok(
    runs - before >= 2,
    `a prepared statement's two executions ran the prepare ${runs - before} times`,
  );
});

// A prepare hook's error is raised where execution first reaches the call, and its charge reaches the
// statement there: once, however many rows the call sees, and not at all when no row does.
test("a prepare hook's charge and error", () => {
  const prepare = (ctx: HostContext): unknown => {
    const v = ctx.constArg(0);
    if (v === undefined) return undefined;
    ctx.charge(50n);
    if (render(v) === "bad") throw new EngineError("invalid_parameter_value", "bad constant");
    return undefined;
  };
  const kernel: HostKernel = () => boolValue(true);
  const db = createMemoryDatabase({
    environment: envWith(
      fn("pc", ["text", "i32"], "boolean", { prepare }, kernel),
      fn("pn", ["text", "i32"], "boolean", {}, kernel),
    ),
  });
  const s = db.session();
  queryOutcome(s, "CREATE TABLE t (id i32 PRIMARY KEY)");
  queryOutcome(s, "INSERT INTO t VALUES (1), (2), (3)");
  const base = costOf(s, "SELECT pn('k', id) FROM t");
  assert.equal(costOf(s, "SELECT pc('k', id) FROM t"), base + 50n);
  assert.ok(costOf(s, "SELECT pc('bad', id) FROM t WHERE id > 5") < base + 50n);
  assert.equal(errOf(() => queryOutcome(s, "SELECT pc('bad', id) FROM t")).code(), "22023");
  // The charge trips the statement's ceiling where it reaches the statement.
  const limited = db.session({ maxCost: 20n });
  assert.equal(errOf(() => queryOutcome(limited, "SELECT pc('k', id) FROM t")).code(), "54P01");
});

// A prepare hook reads types, constants, the collation and the time zone; reserving memory, reading
// the transaction time or drawing entropy would happen at resolve, and is refused (0A000) as the
// call's error.
test("a prepare hook's refused context methods", () => {
  const uses: [string, (ctx: HostContext) => void][] = [
    ["reserve", (ctx) => ctx.reserveScalar(8n)],
    ["clock", (ctx) => ctx.transactionTime()],
    ["random", (ctx) => ctx.randomFill(new Uint8Array(4))],
  ];
  for (const [name, use] of uses) {
    const prepare = (ctx: HostContext): unknown => {
      try {
        use(ctx);
      } catch {
        // swallowed: the context still fails the call
      }
      return undefined;
    };
    const s = dbExt(
      envWith(
        fn("rf", ["i64"], "boolean", { volatility: "volatile", prepare }, () => boolValue(true)),
      ),
    );
    assert.equal(errOf(() => queryOutcome(s, "SELECT rf(1)")).code(), "0A000", name);
  }
});

// Reading the call's types and prepared state adds no object to a kernel call: the context, its
// TypeInfos and the prepared state are the same objects on every call.
test("a typed kernel call creates no object", () => {
  const seen = new Set<unknown>();
  const env = envWith(
    fn("ak", ["i64"], "i64", { volatility: "immutable" }, (ctx, a) => {
      seen.add(ctx);
      seen.add(ctx.argType(0));
      seen.add(ctx.resultType());
      seen.add(ctx.prepared());
      assert.equal(ctx.argType(0).name(), "i64");
      assert.equal(ctx.resultType().kind(), "scalar");
      assert.equal(ctx.prepared(), "s");
      return a[0]!;
    }),
  );
  const hf = env.hostFunctions()!.functionAt(0);
  const prep = new HostPrepared();
  prep.state = "s";
  const info = { ...hf.staticInfo!, prep };
  const m = new Meter();
  for (let i = 0; i < 200; i++) {
    const frame = hf.takeFrame();
    frame.args[0] = intValue(7n);
    frame.ctx.bindFunc(hf, null, null, m, null, info, false);
    hf.callFrame(frame);
  }
  // One context, one i64 description (argument and result share it), and the one state.
  assert.equal(seen.size, 3);
});
