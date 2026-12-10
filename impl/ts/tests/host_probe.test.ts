// The probe rewind invariant and the json types at a host signature's other sites: what the corpus
// cannot express. Mirrors impl/go/host_probe_test.go.
import assert from "node:assert/strict";
import { test } from "node:test";
import { createMemoryDatabase, Environment, type HostFunctionSpec } from "../src/lib.ts";
import type { Expr } from "../src/ast.ts";
import { scalarColType } from "../src/catalog.ts";
import type { AggCtx } from "../src/executor.ts";
import { mergeTimezoneDeps } from "../src/index_dependencies.ts";
import { jsonbIn } from "../src/json.ts";
import { Planning, paramIsNull, paramValue } from "../src/plan_params.ts";
import { castOperandTypeOf, markProbe, rewindProbe, setCastOperandType } from "../src/resolve.ts";
import { ParamTypes, resolvedTypeOf } from "../src/scope.ts";
import { intValue, jsonPathValue, jsonValue, jsonbValue, render } from "../src/value.ts";
import { queryOutcome } from "./util.ts";

// The probe invariant (markProbe): a probe that does not apply leaves the resolution state exactly as
// it found it — every field resolution writes, including the arrays it writes in place, the CAST
// operand types and the planning frame's observations — and a mark rewound twice restores the same
// state both times.
test("a probe's rewind restores the resolution state", () => {
  const planning = Planning.begin();
  try {
    const p = new ParamTypes();
    p.noteCol(0, scalarColType("i32"));
    const outer: Expr = { kind: "literal", literal: { kind: "null" } };
    const inner: Expr = { kind: "literal", literal: { kind: "null" } };
    setCastOperandType(p, outer, resolvedTypeOf("i32"));
    p.timezoneDeps = { dynamic: false, zones: [{ name: "b", version: "1", checksum: 0 }] };
    const ag: AggCtx = { collecting: false, groupKeys: [], specs: [] };
    const snap = () => ({
      types: p.types.map((t) => (t === null ? null : { ...t })),
      outer: castOperandTypeOf(outer),
      inner: castOperandTypeOf(inner),
      flags: [p.uncacheable, p.nonimmutable, p.attemptUnsafe, p.lastSubqueryAttemptSafe],
      zones: { dynamic: p.timezoneDeps.dynamic, zones: [...p.timezoneDeps.zones] },
      frameTypes: planning.probeTypes(),
      frameFacts: planning.probeFacts(),
      specs: ag.specs.length,
    });
    const before = snap();
    const m = markProbe(ag, p);
    for (let round = 1; round <= 2; round++) {
      // What a probe's resolution may write: a widened and a new parameter type (in place), the
      // enclosing CAST's operand type and a nested one's, the plan flags, a zone dependency (sorted
      // in place) and the frame's observations.
      p.noteCol(0, scalarColType("i64"));
      p.noteCol(2, scalarColType("i64"));
      setCastOperandType(p, outer, resolvedTypeOf("i64"));
      setCastOperandType(p, inner, resolvedTypeOf("i64"));
      p.uncacheable = p.nonimmutable = p.attemptUnsafe = p.lastSubqueryAttemptSafe = true;
      mergeTimezoneDeps(p.timezoneDeps, {
        dynamic: true,
        zones: [{ name: "a", version: "1", checksum: 0 }],
      });
      paramValue(0);
      paramIsNull(0);
      ag.specs.push({} as AggCtx["specs"][number]);
      rewindProbe(ag, p, m);
      assert.deepEqual(snap(), before, `rewind ${round}`);
    }
  } finally {
    planning.end();
  }
});

// json, jsonb and jsonpath are preloaded types, so a host function may return one and a host operator
// or aggregate may take one (host-types.md §2.2): the corpus's layouts functions
// (types/host_json_args_jed.test) take them as arguments; here the other sites.
test("a host function, operator or aggregate over the json types", () => {
  const b = Environment.builder();
  const fns: HostFunctionSpec[] = [
    {
      name: "mk_jsonb",
      argTypes: ["i64"],
      result: "jsonb",
      kernel: () => jsonbValue(jsonbIn('{"a": 1, "b": [1, 2]}')),
    },
    { name: "mk_json", argTypes: ["i64"], result: "json", kernel: () => jsonValue('{"a":  1}') },
    {
      name: "mk_path",
      argTypes: ["i64"],
      result: "jsonpath",
      kernel: () => jsonPathValue('$."a"'),
    },
    {
      name: "jb_plus",
      argTypes: ["jsonb", "i64"],
      result: "i64",
      kernel: (_ctx, a) => {
        const j = a[0]!;
        const n = a[1]!;
        const len = j.kind === "jsonb" && j.node.kind === "array" ? j.node.elements.length : 0;
        return intValue(BigInt(len) + (n.kind === "int" ? n.int : 0n));
      },
    },
  ];
  for (const f of fns) b.registerFunction({ ...f, volatility: "immutable" });
  b.registerOperator({ symbol: "+", function: "jb_plus", left: "jsonb", right: "i64" });
  b.registerAggregate({
    name: "jb_count",
    args: ["jsonb"],
    state: "i64",
    result: "i64",
    step: (_ctx, st) => intValue((st.kind === "int" ? st.int : 0n) + 1n),
    initial: intValue(0n),
  });
  const s = createMemoryDatabase({ environment: b.build() }).session();
  s.execute("CREATE TABLE j (id i64 PRIMARY KEY, b jsonb, a json)");
  s.execute("INSERT INTO j VALUES (1, '[1, 2]', '[3]'), (2, '{}', NULL)");
  const rows = (sql: string): string => {
    const o = queryOutcome(s, sql);
    assert.equal(o.kind, "query", sql);
    return o.kind === "query"
      ? o.rows
          .map((r) => r.map((v) => (v.kind === "null" ? "NULL" : render(v))).join("|"))
          .join("; ")
      : "";
  };
  for (const [sql, want] of [
    ["SELECT mk_jsonb(1) -> 'b', jsonb_typeof(mk_jsonb(1))", "[1, 2]|object"],
    ["SELECT mk_json(1), mk_json(1) -> 'a'", '{"a":  1}|1'],
    [`SELECT jsonb_path_query_first('{"a": 2}', mk_path(1))`, "2"],
    ["SELECT b + 1 FROM j ORDER BY id", "3; 1"],
    ["SELECT '[7]' + 1, '[7]'::jsonb + 2", "2|3"],
    ["SELECT jb_count(b), jb_count(a::jsonb), jb_count('[1]') FROM j", "2|1|2"],
  ] as const) {
    assert.equal(rows(sql), want, sql);
  }
  s.execute("INSERT INTO j SELECT 3, mk_jsonb(1), mk_json(1)");
  assert.equal(rows("SELECT b, a FROM j WHERE id = 3"), '{"a": 1, "b": [1, 2]}|{"a":  1}');
});
