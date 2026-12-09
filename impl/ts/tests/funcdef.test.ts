// Function definitions over named kernels (builtin-registration.md D12, step D12a) on the host-API
// surface the corpus cannot express (CLAUDE.md §7): registerKernel's own errors, the
// allowHostKernels envelope, and a file opened without a definition's kernel or with another
// version of it. The SQL surface is in the corpus (ddl/create_function_jed.test,
// types/create_function_kernels_jed.test); the function entry's bytes and corruption checks are in
// fileformat_golden.test.ts (function_table.jed). Mirrors impl/go/funcdef_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import { loadEngine, toImage } from "../src/format.ts";
import {
  createMemoryDatabase,
  Environment,
  type KernelSpec,
  kernelClass,
  kernelEnum,
  kernelType,
} from "../src/lib.ts";
import { Engine, execute } from "../src/tooling.ts";
import { intValue, render, type Value } from "../src/value.ts";
import { errCode, query } from "./util.ts";

const PAGE = 4096;

function negKernel(version: number): KernelSpec {
  return {
    name: "t.example/k.neg",
    args: [kernelType("i64")],
    result: kernelType("i64"),
    kernel: (_ctx, args: Value[]) => {
      const a = args[0]!;
      return intValue(a.kind === "int" ? -a.int : 0n);
    },
    volatility: "immutable",
    traps: false,
    version,
  };
}

function kernelEnv(...kernels: KernelSpec[]): Environment {
  const b = Environment.builder();
  for (const k of kernels) b.registerKernel(k);
  return b.build();
}

// joined renders a query's rows as "v|v; v|v".
function joined(db: Engine, sql: string): string {
  const out = execute(db, sql);
  if (out.kind !== "query") throw new Error(`expected a query result for ${sql}`);
  return out.rows.map((r) => r.map(render).join("|")).join("; ");
}

// registerKernel: a kernel's name is qualified by a component (22023) and unique (42710); its slots
// name known types and classes (42704); its result is no "any" and is polymorphic only over a
// polymorphic argument (42P13); its cost is non-negative and it has a callback (22023).
test("registerKernel errors", () => {
  const id = (_ctx: unknown, args: Value[]): Value => args[0]!;
  const k = (name: string, args: KernelSpec["args"], result: KernelSpec["result"]): KernelSpec => ({
    name,
    args,
    result,
    kernel: id,
  });
  const cases: [string, KernelSpec, string][] = [
    ["an unqualified name", k("neg", [kernelType("i64")], kernelType("i64")), "22023"],
    ["an unknown type", k("t.example/k.f", [kernelType("nosuch")], kernelType("i64")), "42704"],
    ["an unknown class", k("t.example/k.f", [kernelClass("nosuch")], kernelType("i64")), "42704"],
    ["an any result", k("t.example/k.f", [kernelType("any")], kernelType("any")), "42P13"],
    [
      "a polymorphic result over no polymorphic argument",
      k("t.example/k.f", [kernelType("i64")], kernelType("anyelement")),
      "42P13",
    ],
    [
      "a negative cost",
      { ...k("t.example/k.f", [kernelType("i64")], kernelType("i64")), cost: -1n },
      "22023",
    ],
    [
      "no callback",
      { name: "t.example/k.f", args: [kernelType("i64")], result: kernelType("i64") },
      "22023",
    ],
  ];
  for (const [what, spec, code] of cases) {
    assert.equal(
      errCode(() => Environment.builder().registerKernel(spec)),
      code,
      what,
    );
  }
  Environment.builder().registerKernel(
    k("t.example/k.f", [kernelEnum("a", "b")], kernelType("text")),
  );
  const b = Environment.builder();
  b.registerKernel(negKernel(0));
  assert.equal(
    errCode(() => b.registerKernel(negKernel(1))),
    "42710",
    "a duplicate kernel",
  );
});

// Binding a host kernel needs allowHostKernels, which defaults to allowDdl's value; binding one of
// jed's kernels needs only allowDdl; calling a defined function needs neither.
test("allowHostKernels", () => {
  const db = createMemoryDatabase({ environment: kernelEnv(negKernel(0)) });
  const s = db.session({ allowHostKernels: false });
  assert.equal(s.allowHostKernels, false);
  assert.equal(
    errCode(() =>
      s.execute("CREATE FUNCTION neg(i64) RETURNS i64 LANGUAGE internal AS 't.example/k.neg'"),
    ),
    "42501",
  );
  s.execute("CREATE FUNCTION eneg(i64) RETURNS i64 LANGUAGE internal AS 'int64_neg'");
  s.setAllowHostKernels(true);
  s.execute("CREATE FUNCTION neg(i64) RETURNS i64 LANGUAGE internal AS 't.example/k.neg'");
  s.setAllowHostKernels(false);
  assert.deepEqual(query(s, "SELECT neg(4), eneg(5)"), [["-4", "-5"]]);
  // Unset, it follows allowDdl.
  assert.equal(db.session({ allowDdl: false }).allowHostKernels, false);
  assert.equal(db.session().allowHostKernels, true);
});

// A file opens without a definition's kernel, or with another version of it; a call of that
// function is XX002 at the call, everything else works, and the definition can be dropped. With the
// kernel back at its version the call works again.
test("a function's kernel missing on reopen", () => {
  const db = new Engine(kernelEnv(negKernel(1)));
  db.pageSize = PAGE;
  execute(db, "CREATE FUNCTION neg(i64) RETURNS i64 LANGUAGE internal AS 't.example/k.neg'");
  execute(db, "CREATE FUNCTION eneg(i64) RETURNS i64 LANGUAGE internal AS 'int64_neg'");
  const image = toImage(db, PAGE, 1n);
  for (const [what, env] of [
    ["no kernel", new Environment()],
    ["another version", kernelEnv(negKernel(2))],
  ] as const) {
    const e = loadEngine(image, env);
    assert.equal(
      errCode(() => execute(e, "SELECT neg(1)")),
      "XX002",
      `${what}: call`,
    );
    assert.equal(joined(e, "SELECT eneg(3)"), "-3", `${what}: engine-kernel call`);
    execute(e, "DROP FUNCTION neg");
    assert.equal(
      errCode(() => execute(e, "SELECT neg(1)")),
      "42883",
      `${what}: after DROP`,
    );
  }
  assert.equal(joined(loadEngine(image, kernelEnv(negKernel(1))), "SELECT neg(7)"), "-7");
});
