// The host prefix operator registration API (builtin-registration.md §3.4 item 2, extensibility.md
// §4.2.2): which symbols take a prefix form, the facts a prefix operator may declare, the negator
// link recorded both ways, and the built-in negation keeping its operand types. Resolution and
// EXPLAIN are in the corpus (types/host_prefix_operator_jed.test). Mirrors
// impl/go/host_prefix_operator_test.go.
import assert from "node:assert/strict";
import { test } from "node:test";
import {
  createMemoryDatabase,
  EngineError,
  Environment,
  type EnvironmentBuilder,
  type HostOperatorSpec,
} from "../src/lib.ts";
import { type HostRegistration, hostOperatorIndex, sigType } from "../src/host_type.ts";
import { boolValue, textValue, type Value } from "../src/value.ts";
import { query } from "./util.ts";

function stateOf(fn: () => unknown): string {
  try {
    fn();
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    return `?${String(e)}`;
  }
  return "";
}

// hostsOf is a builder's (mutable) host registration.
function hostsOf(b: EnvironmentBuilder): HostRegistration {
  return (b as unknown as { contents: { hosts: HostRegistration } }).contents.hosts;
}

// prefix is a prefix operator's spec.
function prefix(
  symbol: string,
  fn: string,
  right: string,
  facts: Partial<HostOperatorSpec> = {},
): HostOperatorSpec {
  return { symbol, function: fn, right, prefix: true, ...facts };
}

test("host prefix operator registration", () => {
  const b = Environment.builder();
  const kb = (): Value => boolValue(true);
  const kt = (_ctx: unknown, a: Value[]): Value => a[0]!;
  for (const [name, arg, result, kernel] of [
    ["p_t", "text", "bool", kb],
    ["q_t", "text", "bool", kb],
    ["id_t", "text", "text", kt],
    ["id_i", "i64", "i64", kt],
  ] as const) {
    b.registerFunction({ name, argTypes: [arg], result, kernel });
  }
  const cases: [HostOperatorSpec, string][] = [
    // A closed infix symbol's prefix form, a generic symbol, and unary minus over a type the
    // built-in negation does not take.
    [prefix("~", "p_t", "text"), ""],
    [prefix("!!", "q_t", "text", { negator: "~", selectivity: "matching" }), ""],
    [prefix("-", "id_t", "text"), ""],
    // Unary minus over an integer is the built-in's; a second `~ text` is a duplicate.
    [prefix("-", "id_i", "i64"), "42723"],
    [prefix("~", "q_t", "text"), "42723"],
    // The grammar parses `+`, `*` and `<` only as infix.
    [prefix("+", "id_t", "text"), "0A000"],
    [prefix("<", "p_t", "text"), "0A000"],
    [prefix("=>", "p_t", "text"), "42601"],
    // No commutator; a negator and a selectivity class need a boolean result.
    [prefix("@@", "p_t", "text", { commutator: "@@" }), "42P13"],
    [prefix("@@", "id_t", "text", { negator: "~" }), "42P13"],
    [prefix("@@", "id_t", "text", { selectivity: "match" }), "42P13"],
    [prefix("@@", "p_t", "text", { negator: "@@" }), "42P13"],
    // The negator must be registered, and not already linked to another operator.
    [prefix("@@", "p_t", "text", { negator: "@!" }), "42883"],
    [prefix("@@", "p_t", "text", { negator: "~" }), "42P13"],
    // The function takes exactly the operand type.
    [prefix("@@", "p_t", "i64"), "42883"],
    [prefix("@@", "p_t", "nosuch"), "42704"],
  ];
  for (const [spec, want] of cases) {
    assert.equal(
      stateOf(() => b.registerOperator(spec)),
      want,
      `${spec.symbol} ${spec.function}(${spec.right})`,
    );
  }
  const reg = hostsOf(b);
  const text = sigType(reg.types, "text");
  const tilde = reg.operators[hostOperatorIndex(reg, "~", text, text, true)]!;
  const bang = reg.operators[hostOperatorIndex(reg, "!!", text, text, true)]!;
  assert.equal(tilde.negator, "!!");
  assert.equal(bang.negator, "~");
  assert.equal(tilde.prefix, true);
  assert.equal(bang.selectivity, "matching");
  assert.ok(
    hostOperatorIndex(reg, "~", text, text, false) < 0,
    "a prefix operator was found as a binary one",
  );
});

test("host prefix operator resolves", () => {
  const b = Environment.builder();
  b.registerFunction({
    name: "wrap",
    argTypes: ["text"],
    result: "text",
    volatility: "immutable",
    kernel: (_ctx, a) => textValue(`<${a[0]!.kind === "text" ? a[0]!.text : ""}>`),
  });
  b.registerOperator(prefix("-", "wrap", "text"));
  const s = createMemoryDatabase({ environment: b.build() }).session();
  for (const [sql, want] of [
    ["SELECT - 'a'::text", "<a>"],
    ["SELECT - 5::i64", "-5"],
    ["SELECT - - 'a'::text", "<<a>>"],
  ] as const) {
    assert.deepEqual(query(s, sql), [[want]], sql);
  }
});
