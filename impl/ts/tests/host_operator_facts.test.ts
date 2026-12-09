// The host operator registration API's planner facts (builtin-registration.md §3.3 items 5, 6;
// extensibility.md §4.2.2): defaults, the commutator / negator validation PostgreSQL's CREATE
// OPERATOR applies, the link recorded both ways, and a failed registration changing nothing. The
// planner's use of the facts — a commuted GiST bound, a declared selectivity in an estimate — is in
// the corpus (query/host_operator_facts_jed.test). Mirrors impl/go/host_operator_facts_test.go.
import assert from "node:assert/strict";
import { test } from "node:test";
import type { BinaryOp } from "../src/ast.ts";
import {
  EngineError,
  Environment,
  type EnvironmentBuilder,
  type HostOperatorSpec,
  type OperatorSelectivity,
} from "../src/lib.ts";
import { boolValue } from "../src/value.ts";
import {
  type HostOperatorEntry,
  type HostRegistration,
  hostOperatorIndex,
  sigType,
} from "../src/host_type.ts";
import {
  commutatorOf,
  flipCompare,
  negateCompare,
  operatorSelectivityClass,
} from "../src/operator_facts.ts";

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

test("host operator facts: registration, validation and links", () => {
  const b = Environment.builder();
  const k = () => boolValue(true);
  for (const [name, args, result] of [
    ["f_ti", ["text", "i64"], "bool"],
    ["f_it", ["i64", "text"], "bool"],
    ["f_tt", ["text", "text"], "bool"],
    ["f_int", ["text", "i64"], "i64"],
  ] as const) {
    b.registerFunction({ name, argTypes: [...args], result, kernel: k });
  }
  const reg = hostsOf(b);
  const entry = (sym: string, l: string, r: string): HostOperatorEntry | null => {
    const i = hostOperatorIndex(reg, sym, sigType(reg.types, l), sigType(reg.types, r));
    return i < 0 ? null : reg.operators[i]!;
  };
  const op = (
    symbol: string,
    fn: string,
    left: string,
    right: string,
    facts: Partial<HostOperatorSpec> = {},
  ): HostOperatorSpec => ({ symbol, function: fn, left, right, ...facts });
  const cases: [HostOperatorSpec, string][] = [
    // The commutator over (i64, text) is not registered yet.
    [op("##", "f_ti", "text", "i64", { commutator: "##" }), "42883"],
    [op("##", "f_ti", "text", "i64"), ""],
    // The later of a pair names the earlier: both get the link.
    [op("##", "f_it", "i64", "text", { commutator: "##" }), ""],
    // An operator over one type may commute with itself.
    [op("##", "f_tt", "text", "text", { commutator: "##" }), ""],
    // Over two types, naming itself means a (right, left) operator, which must exist.
    [op("#@#", "f_ti", "text", "i64", { commutator: "#@#" }), "42883"],
    // ## over (text, i64) is already the commutator of ## over (i64, text).
    [op("#@#", "f_it", "i64", "text", { commutator: "##" }), "42P13"],
    [op("#@#", "f_ti", "text", "i64", { selectivity: "matching" }), ""],
    [op("#!#", "f_ti", "text", "i64", { negator: "#!#" }), "42P13"],
    [op("#!#", "f_ti", "text", "i64", { negator: "#?#" }), "42883"],
    [op("#!#", "f_ti", "text", "i64", { negator: "#@#" }), ""],
    // #@# is already #!#'s negator.
    [op("#?#", "f_ti", "text", "i64", { negator: "#@#" }), "42P13"],
    // Only a boolean operator has a negator or a selectivity class.
    [op("#%#", "f_int", "text", "i64", { negator: "##" }), "42P13"],
    [op("#%#", "f_int", "text", "i64", { selectivity: "match" }), "42P13"],
    [
      op("#%#", "f_ti", "text", "i64", { selectivity: "rare" as unknown as OperatorSelectivity }),
      "22023",
    ],
    [op("#%#", "f_int", "text", "i64"), ""],
  ];
  for (const [spec, want] of cases) {
    const before = reg.operators.length;
    const got = stateOf(() => b.registerOperator(spec));
    assert.equal(
      got,
      want,
      `registerOperator(${spec.left} ${spec.symbol} ${spec.right}, commutator ${spec.commutator}, negator ${spec.negator})`,
    );
    if (got !== "") {
      assert.equal(
        reg.operators.length,
        before,
        `failed registerOperator(${spec.symbol}) recorded`,
      );
    }
  }
  for (const [sym, l, r, commutator, negator, selectivity] of [
    ["##", "text", "i64", "##", "", "opaque"],
    ["##", "i64", "text", "##", "", "opaque"],
    ["##", "text", "text", "##", "", "opaque"],
    ["#@#", "text", "i64", "", "#!#", "matching"],
    ["#!#", "text", "i64", "", "#@#", "opaque"],
    ["#%#", "text", "i64", "", "", "opaque"],
  ] as const) {
    const e = entry(sym, l, r);
    assert.ok(e !== null, `${l} ${sym} ${r}: not registered`);
    assert.deepEqual(
      { commutator: e.commutator, negator: e.negator, selectivity: e.selectivity },
      { commutator, negator, selectivity },
      `${l} ${sym} ${r}`,
    );
  }
  // The facts survive build and are what the planner reads.
  const env = b.build();
  const fn = entry("#@#", "text", "i64")!.fn;
  const o = env.hostFunctions()!.operatorOf("#@#", fn);
  assert.ok(o !== null && o.negator === "#!#" && o.selectivity === "matching");
});

// The comparison flips and negations, and the array/range commutators, come from the catalog's
// commutator and negator fields (builtin-registration.md §3.3 item 6), with PostgreSQL's pairs.
test("built-in operator facts come from the catalog", () => {
  for (const [op, flip, neg] of [
    ["eq", "eq", "ne"],
    ["ne", "ne", "eq"],
    ["lt", "gt", "ge"],
    ["gt", "lt", "le"],
    ["le", "ge", "gt"],
    ["ge", "le", "lt"],
  ] as const) {
    assert.equal(flipCompare(op), flip, `flip ${op}`);
    assert.equal(negateCompare(op), neg, `negate ${op}`);
  }
  for (const [op, com] of [
    ["contains", "containedBy"],
    ["containedBy", "contains"],
    ["overlaps", "overlaps"],
  ] as [BinaryOp, BinaryOp][]) {
    assert.equal(commutatorOf(op), com, `commutatorOf(${op})`);
  }
  assert.equal(operatorSelectivityClass("like"), "match");
  assert.equal(operatorSelectivityClass("eq"), "opaque");
});
