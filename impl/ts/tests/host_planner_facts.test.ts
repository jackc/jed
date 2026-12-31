// Declared planner facts on host functions (spec/design/builtin-registration.md §3.3 item 1, D2;
// planner.md §3.2, §3.5): the registration API's defaults and fields, the class the planner reads,
// and a volatile function that never moves — host-API surface the corpus cannot express (its test
// extensions register only immutable functions; types/host_planner_facts_jed.test covers the rest).
// Mirrors impl/go/host_planner_facts_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import type { HostFuncEntry } from "../src/extension.ts";
import {
  createMemoryDatabase,
  Environment,
  type HostFunctionSpec,
  type Volatility,
} from "../src/lib.ts";
import type { Session } from "../src/shared.ts";
import { hostTrapClass, type TrapClass } from "../src/trap_class.ts";
import type { Value } from "../src/value.ts";
import { queryOutcome } from "./util.ts";

function rowsOf(s: Session, sql: string): Value[][] {
  const o = queryOutcome(s, sql);
  if (o.kind !== "query") throw new Error(`expected a query result for ${sql}`);
  return o.rows;
}

test("host planner facts: defaults and declarations", () => {
  const shapes: Record<string, Omit<HostFunctionSpec, "name" | "argTypes" | "result">> = {
    row: { kernel: (_ctx, args) => args[0]! },
    batch: {
      batchKernel: (_ctx, args, out) => {
        out.push(...args[0]!);
      },
    },
    lane: {
      laneKernel: (_ctx, args, out) => {
        (out as BigInt64Array).set(args[0] as BigInt64Array);
      },
    },
  };
  for (const [shape, kernel] of Object.entries(shapes)) {
    const spec: HostFunctionSpec = { name: "f", argTypes: ["i64"], result: "i64", ...kernel };
    const b = Environment.builder();
    b.registerFunction(spec);
    b.registerFunction({ ...spec, name: "g", traps: false, preservesEquality: true });
    const reg = b.build().hostFunctions()!;
    const f = reg.functionAt(0);
    assert.equal(f.traps, true, `${shape}: default traps`);
    assert.equal(f.preservesEquality, false, `${shape}: default preservesEquality`);
    const g = reg.functionAt(1);
    assert.equal(g.traps, false, `${shape}: the registered entry carries traps`);
    assert.equal(
      g.preservesEquality,
      true,
      `${shape}: the registered entry carries preservesEquality`,
    );
  }
});

test("host planner facts: hostTrapClass", () => {
  const cases: [boolean, boolean, Volatility, TrapClass][] = [
    [true, false, "immutable", "may"],
    [true, true, "immutable", "may"], // preservesEquality is read only with traps = false
    [false, false, "immutable", "lossy"],
    [false, true, "immutable", "none"],
    [false, true, "stable", "none"],
    [false, true, "volatile", "may"], // a volatile function never moves
  ];
  for (const [traps, preservesEquality, volatility, want] of cases) {
    const f = { traps, preservesEquality, volatility } as unknown as HostFuncEntry;
    assert.equal(
      hostTrapClass(f),
      want,
      `traps=${traps} preservesEquality=${preservesEquality} volatility=${volatility}`,
    );
  }
});

test("a wide join projection does not replay a non-trapping host predicate", () => {
  let calls = 0;
  const b = Environment.builder();
  b.registerFunction({
    name: "tracked",
    argTypes: ["i64"],
    result: "i64",
    volatility: "immutable",
    traps: false,
    kernel: (_ctx, args) => {
      calls++;
      return args[0]!;
    },
  });
  const s = createMemoryDatabase({ environment: b.build() }).session();
  s.setMaxCost(1_000_000n);
  s.setLifetimeMaxCost(10_000_000n);
  s.execute("CREATE TABLE a (id i64 PRIMARY KEY, k i64)");
  s.execute("CREATE TABLE b (id i64 PRIMARY KEY, k i64)");
  s.execute("INSERT INTO a SELECT x, x%2 FROM generate_series(1,32) AS s(x)");
  s.execute("INSERT INTO b VALUES (100, 1), (101, 0)");
  s.execute("ANALYZE a");
  s.execute("ANALYZE b");

  // The sum's input exceeds the compact integer representation only
  // after all probes have been evaluated. Count actual host invocations.
  const sql = `SELECT SUM(v) FROM (
    SELECT a.id + 9007199254740992 AS v FROM a
    WHERE EXISTS (SELECT 1 FROM b WHERE a.k=b.k AND a.id<>b.id AND tracked(b.id)>0)
  ) AS t`;
  const plan = rowsOf(s, `EXPLAIN (VERBOSE) ${sql}`);
  assert.ok(plan.some((r) => r[2]?.kind === "text" && r[2].text.includes("Hash Semi Join")));
  rowsOf(s, sql);
  assert.equal(calls, 2, "one call per build row");
});

// scanFilterHas reports whether EXPLAIN (VERBOSE) of sql shows a scan of rel whose pushed filter
// contains call.
function scanFilterHas(s: Session, sql: string, rel: string, call: string): boolean {
  for (const r of rowsOf(s, `EXPLAIN (VERBOSE) ${sql}`)) {
    if (r.length < 3) continue;
    const op = r[1]!;
    const detail = r[2]!;
    if (op.kind !== "text" || op.text !== `Scan ${rel}`) continue;
    if (detail.kind === "text" && detail.text.includes("filter=") && detail.text.includes(call)) {
      return true;
    }
  }
  return false;
}

test("host planner facts: a declared traps = false moves a conjunct", () => {
  const fn = (name: string, volatility: Volatility, traps?: boolean): HostFunctionSpec => ({
    name,
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, args) => args[0]!,
    volatility,
    ...(traps === undefined ? {} : { traps }),
  });
  const b = Environment.builder();
  for (const f of [
    fn("nt_imm", "immutable", false),
    fn("nt_stable", "stable", false),
    fn("nt_vol", "volatile", false),
    fn("may_trap", "immutable"),
  ]) {
    b.registerFunction(f);
  }
  const s = createMemoryDatabase({ environment: b.build() }).session();
  for (const stmt of [
    "CREATE TABLE a (id i32 PRIMARY KEY, x i64)",
    "CREATE TABLE b (id i32 PRIMARY KEY, aid i32)",
    "INSERT INTO a VALUES (1, 1), (2, 2), (3, 3)",
    "INSERT INTO b VALUES (10, 1), (11, 2), (12, 3)",
  ]) {
    s.execute(stmt);
  }
  for (const [name, moves] of [
    ["nt_imm", true],
    ["nt_stable", true],
    ["nt_vol", false],
    ["may_trap", false],
  ] as const) {
    const sql = `SELECT a.id FROM a JOIN b ON a.id = b.aid WHERE ${name}(a.x) > 1`;
    assert.equal(scanFilterHas(s, sql, "a", `${name}(`), moves, `${name}: moved onto a's scan`);
    assert.equal(rowsOf(s, `${sql} ORDER BY a.id`).length, 2, `${name}: rows`);
  }
});
