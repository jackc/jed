// Component order (builtin-registration.md D1, §8 item 10): a host registration's precedence is its
// extension-level component's place (EnvironmentBuilder.component), set by the component's first
// registration. Host-API surface, so unit tests (CLAUDE.md §7); the corpus's tiers extension shows
// the same rules from SQL (types/host_component_order_jed.test). A port of
// impl/go/component_order_test.go and impl/go/hostext/inet/component_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import {
  createMemoryDatabase,
  EngineError,
  type Environment,
  EnvironmentBuilder,
} from "../src/lib.ts";
import type { HostAggregateSpec, HostFunctionSpec } from "../src/lib.ts";
import { INET_COMPONENT_ID, registerInet } from "../src/hostext/inet.ts";
import type { ScalarType } from "../src/types.ts";
import { hostIntValue } from "../src/host_type.ts";
import { intValue, textValue, type Value } from "../src/value.ts";
import type { Session } from "../src/shared.ts";
import { queryOutcome } from "./util.ts";

function kindOf(v: Value): string {
  return v.kind === "int" ? "int" : "other";
}

// probe is name(argTypes) -> text returning `tag:` and the kinds of the values it received.
function probe(name: string, argTypes: ScalarType[], tag: string): HostFunctionSpec {
  return {
    name,
    argTypes,
    result: "text",
    kernel: (_ctx, args) => textValue(`${tag}:${args.map(kindOf).join(",")}`),
  };
}

// pickFn is name(<ty>) -> text, returning tag (strict).
function pickFn(name: string, ty: ScalarType, tag: string): HostFunctionSpec {
  return { name, argTypes: [ty], result: "text", kernel: () => textValue(tag) };
}

type Step = (b: EnvironmentBuilder) => void;

// componentFns registers fs, in order, in component comp ("" for the default component).
function componentFns(comp: string, ...fs: HostFunctionSpec[]): Step {
  return (b) => {
    const reg = (b: EnvironmentBuilder): void => {
      for (const f of fs) b.registerFunction(f);
    };
    if (comp === "") reg(b);
    else b.component(comp, reg);
  };
}

function componentDb(env: Environment): Session {
  const s = createMemoryDatabase({ environment: env }).session();
  s.execute("CREATE TABLE c (id i32 PRIMARY KEY, s i16, i i32, b i64, r f32)");
  s.execute("INSERT INTO c VALUES (1, 2, 3, 4, 0.5)");
  return s;
}

// componentEnv runs steps in order on a new builder and opens a database over the result.
function componentEnv(...steps: Step[]): Session {
  const b = new EnvironmentBuilder();
  for (const step of steps) step(b);
  return componentDb(b.build());
}

function oneVal(s: Session, sql: string, ...params: Value[]): Value {
  const o = queryOutcome(s, sql, params);
  if (o.kind !== "query" || o.rows.length !== 1 || o.rows[0]!.length !== 1) {
    throw new Error(`expected one scalar row for ${sql}`);
  }
  return o.rows[0]![0]!;
}

function textOf(s: Session, sql: string, ...params: Value[]): string {
  const v = oneVal(s, sql, ...params);
  if (v.kind !== "text") throw new Error(`expected text from ${sql}, got ${v.kind}`);
  return v.text;
}

function codeOf(fn: () => unknown): string {
  try {
    fn();
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    throw e;
  }
  return "no error";
}

const Q = "SELECT f(s, s) FROM c WHERE id = 1";
const fa = (): HostFunctionSpec => probe("f", ["i32", "i64"], "a");
const fb = (): HostFunctionSpec => probe("f", ["i64", "i32"], "b");

// (i16, i16) scores 3 against both f(i32, i64) and f(i64, i32). Within one component that is 42725;
// across two, the earlier component wins (D1 item 2).
test("component coercion tie goes to the earlier component", () => {
  assert.equal(
    textOf(componentEnv(componentFns("test/a", fa()), componentFns("test/b", fb())), Q),
    "a:int,int",
  );
  assert.equal(
    textOf(componentEnv(componentFns("test/b", fb()), componentFns("test/a", fa())), Q),
    "b:int,int",
  );
  // One component: ambiguous, as PostgreSQL's one schema is.
  const one = componentEnv(componentFns("test/a", fa(), fb()));
  assert.equal(
    codeOf(() => queryOutcome(one, Q)),
    "42725",
  );
  // A component's place is its first registration, of any function: test/b registered first, and
  // entering it again later keeps that place.
  const other = pickFn("other", "i64", "x");
  assert.equal(
    textOf(
      componentEnv(
        componentFns("test/b", other),
        componentFns("test/a", fa()),
        componentFns("test/b", fb()),
      ),
      Q,
    ),
    "b:int,int",
  );
  // The default component is placed the same way.
  const d = (): HostFunctionSpec => probe("f", ["i64", "i32"], "d");
  assert.equal(
    textOf(componentEnv(componentFns("", d()), componentFns("test/a", fa())), Q),
    "d:int,int",
  );
  assert.equal(
    textOf(componentEnv(componentFns("test/a", fa()), componentFns("", d())), Q),
    "a:int,int",
  );
  // A strictly cheaper match in a later component still wins (D1 item 6).
  assert.equal(
    textOf(
      componentEnv(
        componentFns("test/a", fa()),
        componentFns("test/c", probe("f", ["i32", "i32"], "c")),
      ),
      Q,
    ),
    "c:int,int",
  );
  // The function's own component identity is not its component: two functions of one component with
  // different identities stay ambiguous.
  const ids = componentEnv(
    componentFns("test/a", { ...fa(), componentId: "x/1" }, { ...fb(), componentId: "x/2" }),
  );
  assert.equal(
    codeOf(() => queryOutcome(ids, Q)),
    "42725",
  );
});

// The earliest component with a candidate decides a call with unknown arguments alone, 42725
// included (D1 item 3).
test("component decides an unknown argument", () => {
  // One overload per component: the earlier decides.
  let s = componentEnv(
    componentFns("test/a", pickFn("pick", "i32", "i32")),
    componentFns("test/b", pickFn("pick", "i64", "i64")),
  );
  assert.equal(oneVal(s, "SELECT pick(NULL)").kind, "null");
  assert.equal(textOf(s, "SELECT pick($1)", intValue(1n)), "i32");
  assert.equal(
    codeOf(() => queryOutcome(s, "SELECT pick($1)", [intValue(3_000_000_000n)])),
    "22003",
  );
  // A later text overload does not capture an earlier component's call with an unknown argument. A
  // bare string literal is text first (functions.md §9.1), so pick('5') is an exact match of the
  // later pick(text), as beside a built-in.
  s = componentEnv(
    componentFns("test/a", pickFn("pick", "i64", "i64")),
    componentFns("test/b", pickFn("pick", "text", "text")),
  );
  assert.equal(textOf(s, "SELECT pick($1)", intValue(5n)), "i64");
  assert.equal(oneVal(s, "SELECT pick(NULL)").kind, "null");
  assert.equal(textOf(s, "SELECT pick('5')"), "text");
  // In one component the string category's preference picks pick(text) for an unknown argument.
  s = componentEnv(
    componentFns("test/a", pickFn("pick", "i64", "i64"), pickFn("pick", "text", "text")),
  );
  assert.equal(textOf(s, "SELECT pick($1)", textValue("5")), "text");
  // The earlier component's tie is 42725 even though the later one's text overload would be
  // preferred among all three.
  s = componentEnv(
    componentFns("test/a", pickFn("pick", "i32", "i32"), pickFn("pick", "i64", "i64")),
    componentFns("test/b", pickFn("pick", "text", "text")),
  );
  assert.equal(
    codeOf(() => queryOutcome(s, "SELECT pick(NULL)")),
    "42725",
  );
});

// toBuilder keeps each component's place.
test("component order survives toBuilder", () => {
  const b0 = new EnvironmentBuilder();
  componentFns("test/a", fa())(b0);
  const b = b0.build().toBuilder();
  componentFns("test/b", fb())(b);
  assert.equal(textOf(componentDb(b.build()), Q), "a:int,int");
});

// The aggregates are tiered the same way.
test("component aggregate tie goes to the earlier component", () => {
  const agg = (args: string[], tag: string): HostAggregateSpec => ({
    name: "pickagg",
    args,
    state: "text",
    result: "text",
    step: () => textValue(tag),
    initial: textValue(""),
  });
  for (const [first, second] of [
    ["a", "b"],
    ["b", "a"],
  ] as const) {
    const mk = { a: agg(["i32", "i64"], "a"), b: agg(["i64", "i32"], "b") };
    const bld = new EnvironmentBuilder();
    for (const k of [first, second]) bld.component(`test/${k}`, (b) => b.registerAggregate(mk[k]));
    const s = createMemoryDatabase({ environment: bld.build() }).session();
    s.execute("CREATE TABLE c (id i32 PRIMARY KEY, s i16)");
    s.execute("INSERT INTO c VALUES (1, 2)");
    assert.equal(textOf(s, "SELECT pickagg(s, s) FROM c"), first);
  }
});

// An operator's tier is the component that registered the operator, not its function's.
test("component operator tier is the operator's", () => {
  const op =
    (fn: string, left: string, right: string): Step =>
    (b) => {
      b.registerOperator({ symbol: "<#>", function: fn, left, right });
    };
  // Both functions in the default component, registered a then b; the operators in test/b first,
  // then test/a.
  let s = componentEnv(
    componentFns("", probe("op_a", ["i32", "i64"], "a"), probe("op_b", ["i64", "i32"], "b")),
    (b) => b.component("test/b", op("op_b", "i64", "i32")),
    (b) => b.component("test/a", op("op_a", "i32", "i64")),
  );
  assert.equal(textOf(s, "SELECT s <#> s FROM c WHERE id = 1"), "b:int,int");
  // Unknown operands: the earliest component with a candidate decides.
  assert.equal(textOf(s, "SELECT $1 <#> $2", intValue(1n), intValue(2n)), "b:int,int");
  // One component: ambiguous.
  s = componentEnv(
    componentFns("", probe("op_a", ["i32", "i64"], "a"), probe("op_b", ["i64", "i32"], "b")),
    (b) =>
      b.component("test/a", (b) => {
        op("op_a", "i32", "i64")(b);
        op("op_b", "i64", "i32")(b);
      }),
  );
  assert.equal(
    codeOf(() => queryOutcome(s, "SELECT s <#> s FROM c WHERE id = 1")),
    "42725",
  );
});

// The builder's private state, read by the scope test.
type BuilderState = {
  scope: string;
  contents: { functions: { name: string; component: string }[]; componentOrder: string[] };
};

// The scope's validation, nesting and error handling.
test("component scope", () => {
  const b = new EnvironmentBuilder();
  const st = b as unknown as BuilderState;
  let called = false;
  assert.equal(
    codeOf(() =>
      b.component("", () => {
        called = true;
      }),
    ),
    "22023",
  );
  assert.equal(called, false, 'component("") ran its function');
  // The register function's exception propagates, and the scope ends with it.
  const boom = new Error("boom");
  assert.throws(
    () =>
      b.component("test/a", () => {
        throw boom;
      }),
    (e) => e === boom,
  );
  assert.equal(st.scope, "", "scope after a failed component");
  // A nested scope holds its own registrations and restores the outer one.
  b.component("test/outer", (b) => {
    b.registerFunction(pickFn("n1", "i64", "outer"));
    b.component("test/inner", (b) => b.registerFunction(pickFn("n2", "i64", "inner")));
    b.registerFunction(pickFn("n3", "i64", "outer"));
  });
  const got = new Map(st.contents.functions.map((f) => [f.name, f.component]));
  assert.equal(got.get("n1"), "test/outer");
  assert.equal(got.get("n2"), "test/inner");
  assert.equal(got.get("n3"), "test/outer");
  // A scope that registers nothing (test/a above) is not placed.
  assert.deepEqual(st.contents.componentOrder, ["test/outer", "test/inner"]);
});

// A cast is registered by the component that registered its source or target type (D1 item 5), so
// one extension cannot add a cast over another's type.
test("component owns its types' casts", () => {
  const b = new EnvironmentBuilder();
  b.component("test/a", (b) => {
    b.registerType({
      name: "money",
      componentId: "test/money",
      class: "int64",
      input: (text: string): bigint => BigInt(text),
      output: (v: bigint): string => `${v}`,
    });
    b.registerFunction({
      name: "money",
      argTypes: ["i64"],
      result: "money",
      kernel: (_ctx, args) => hostIntValue("money", (args[0] as { int: bigint }).int),
    });
  });
  const cast = {
    source: "i64",
    target: "money",
    function: "money",
    context: "assignment",
  } as const;
  // Another component, and the default one, do not own money.
  assert.equal(
    codeOf(() => b.component("test/b", (b) => b.registerCast(cast))),
    "42501",
  );
  assert.equal(
    codeOf(() => b.registerCast(cast)),
    "42501",
  );
  // Its own component does, entered again.
  b.component("test/a", (b) => b.registerCast(cast));
});

// inet registers under its own component, so a registration outside it, or in another component,
// cannot add a cast or GiST opclass over its types (D1 item 5): 42501, checked before the pair's or
// type's duplicate.
test("inet's component owns its types", () => {
  const b = new EnvironmentBuilder();
  registerInet(b);
  const cast = { source: "inet", target: "text", function: "text", context: "explicit" } as const;
  assert.equal(
    codeOf(() => b.registerCast(cast)),
    "42501",
  );
  assert.equal(
    codeOf(() => b.component("other", (b) => b.registerCast(cast))),
    "42501",
  );
  assert.equal(
    codeOf(() =>
      b.registerGistOpclass("cidr", {
        name: "x",
        union: () => new Uint8Array(),
        consistent: () => true,
      } as never),
    ),
    "42501",
  );
  // inet's own component, entered again, owns them: the pair's duplicate check applies.
  assert.equal(
    codeOf(() => b.component(INET_COMPONENT_ID, (b) => b.registerCast(cast))),
    "42710",
  );
});
