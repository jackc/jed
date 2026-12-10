// Host window functions and definitions (builtin-registration.md §3.4 item 5; extensibility.md
// §4.2.10) on the surface the corpus cannot express (CLAUDE.md §7): the accessor's bounds at extreme
// offsets and its partition state, cancellation between rows, the argument cache charged to the
// query's memory, and the registration errors. The v80 function entry's bytes and corruption checks,
// and a file opened without a window definition's kernel, are in fileformat_golden.test.ts
// (window_function_table.jed). Behavior is the corpus's (types/host_window_jed.test,
// types/create_function_window_jed.test). Mirrors impl/go/host_window_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import { withCancellation } from "../src/cancel.ts";
import {
  createMemoryDatabase,
  EngineError,
  Environment,
  type HostFunctionSpec,
  type HostKernel,
  type HostWindow,
  type HostWindowKernel,
  type KernelSpec,
  kernelType,
  type Session,
  type WindowSeek,
} from "../src/lib.ts";
import { intValue, render, textValue, type Value } from "../src/value.ts";

function codeOf(f: () => unknown): string {
  try {
    f();
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    throw e;
  }
  return "";
}

// joined renders a query's rows as "v|v; v|v".
function joined(s: Session, sql: string): string {
  const out: string[] = [];
  for (const r of s.query(sql)) out.push(r.map(render).join("|"));
  return out.join("; ");
}

// Frame sensitivity belongs to a window function or kernel (22023); a window function or kernel
// takes no prepare hook or size-scaled cost (0A000) and no ROWS (22023); one kind per name (42723),
// a built-in window function's name aside.
test("host window function registration errors", () => {
  const win: HostWindowKernel = (_ctx, w) => intValue(BigInt(w.currentPosition()));
  const scalar: HostKernel = (_ctx, a: Value[]) => a[0]!;
  const prepare = (): unknown => undefined;
  const wfn = (
    name: string,
    argTypes: string[],
    extra: Partial<HostFunctionSpec> = {},
  ): HostFunctionSpec => ({ name, argTypes, result: "i64", windowKernel: win, ...extra });
  const cases: [string, HostFunctionSpec, string][] = [
    [
      "frame-sensitive scalar function",
      { name: "w", argTypes: ["i64"], result: "i64", kernel: scalar, frameSensitive: false },
      "22023",
    ],
    ["a prepare hook", wfn("w", [], { prepare }), "0A000"],
    ["a size-scaled cost", wfn("w", ["text"], { sizeCost: 1n }), "0A000"],
    ["ROWS", wfn("w", [], { rows: 5n }), "22023"],
    ["a built-in scalar name", wfn("abs", ["i64"]), "42723"],
    ["a built-in aggregate name", wfn("count", ["i64"]), "42723"],
    ["a built-in window name", wfn("row_number", ["i64"]), ""],
    ["a window function", wfn("w", ["i64"], { frameSensitive: true, cost: 4n }), ""],
  ];
  for (const [what, spec, code] of cases) {
    assert.equal(
      codeOf(() => Environment.builder().registerFunction(spec)),
      code,
      what,
    );
  }
  const b = Environment.builder();
  b.registerFunction(wfn("w", []));
  assert.equal(
    codeOf(() =>
      b.registerFunction({ name: "w", argTypes: ["text"], result: "text", kernel: scalar }),
    ),
    "42723",
    "a scalar function beside a window function",
  );
  assert.equal(
    codeOf(() => b.registerFunction(wfn("w", ["text"]))),
    "",
    "a second window function of the name",
  );
  const k = (extra: Partial<KernelSpec>): KernelSpec => ({
    name: "t.example/k.w",
    args: [],
    result: kernelType("i64"),
    windowKernel: win,
    ...extra,
  });
  const kernelCases: [string, KernelSpec, string][] = [
    [
      "frame-sensitive scalar kernel",
      {
        name: "t.example/k.w",
        args: [],
        result: kernelType("i64"),
        kernel: scalar,
        frameSensitive: true,
      },
      "22023",
    ],
    ["a window kernel prepare hook", k({ prepare }), "0A000"],
    ["a window kernel size cost", k({ args: [kernelType("text")], sizeCost: 2n }), "0A000"],
    ["a window kernel ROWS", k({ rows: 3n }), "22023"],
    ["a window kernel", k({ frameSensitive: true }), ""],
  ];
  for (const [what, spec, code] of kernelCases) {
    assert.equal(
      codeOf(() => Environment.builder().registerKernel(spec)),
      code,
      what,
    );
  }
});

// probeWindowEnv registers probe(i64) → text, frame-sensitive: at each row, the accessor's answers at
// extreme and edge offsets, and a count of its calls kept as partition state; reader(text) → i64
// reads its argument at every row of the partition at the partition's first row; stopper() → i64
// calls onRow before each row.
function probeWindowEnv(onRow: (pos: number) => void): Environment {
  const probe: HostWindowKernel = (_ctx, w: HostWindow) => {
    const parts: string[] = [];
    const show = (v: Value | null): string => (v === null ? "NULL:false:" : `${render(v)}:true:`);
    const inp = (off: number, seek: WindowSeek): void => {
      parts.push(show(w.argInPartition(0, off, seek)));
    };
    const fr = (off: number, seek: WindowSeek): void => {
      parts.push(show(w.argInFrame(0, off, seek)));
    };
    inp(Number.MAX_SAFE_INTEGER, "current");
    inp(Number.MIN_SAFE_INTEGER, "current");
    inp(Number.MIN_SAFE_INTEGER, "tail");
    inp(-1, "head");
    inp(1, "tail");
    inp(0, "tail");
    fr(Number.MIN_SAFE_INTEGER, "tail");
    fr(Number.MAX_SAFE_INTEGER, "head");
    fr(-1, "head");
    fr(1, "tail");
    fr(0, "head");
    const n = ((w.partitionState() as number | undefined) ?? 0) + 1;
    w.setPartitionState(n);
    parts.push(String(n));
    return textValue(parts.join(" "));
  };
  const reader: HostWindowKernel = (_ctx, w) => {
    if (w.currentPosition() === 0) {
      for (let p = 0; p < w.partitionRowCount(); p++) w.argInPartition(0, p, "head");
    }
    return intValue(BigInt(w.currentPosition()));
  };
  const stopper: HostWindowKernel = (_ctx, w) => {
    onRow(w.currentPosition());
    return intValue(BigInt(w.currentPosition()));
  };
  return Environment.builder()
    .registerFunction({
      name: "probe",
      argTypes: ["i64"],
      result: "text",
      windowKernel: probe,
      frameSensitive: true,
    })
    .registerFunction({ name: "reader", argTypes: ["text"], result: "i64", windowKernel: reader })
    .registerFunction({ name: "stopper", argTypes: [], result: "i64", windowKernel: stopper })
    .build();
}

// Offsets past either end — the extreme safe integers included — read out of the partition or frame
// without overflowing; the frame's head and tail read inward only; the partition state starts empty
// in each partition.
test("host window accessor bounds", () => {
  const s = createMemoryDatabase({ environment: probeWindowEnv(() => {}) }).session();
  s.execute("CREATE TABLE t (id i32 PRIMARY KEY, g i32, n i64)");
  s.execute("INSERT INTO t VALUES (1, 1, 10), (2, 1, 20), (3, 2, 30)");
  const got = joined(
    s,
    "SELECT probe(n) OVER (PARTITION BY g ORDER BY id ROWS BETWEEN CURRENT ROW AND 1 FOLLOWING) FROM t ORDER BY id",
  );
  const want = [
    "NULL:false: NULL:false: NULL:false: NULL:false: NULL:false: 20:true: NULL:false: NULL:false: NULL:false: NULL:false: 10:true: 1",
    "NULL:false: NULL:false: NULL:false: NULL:false: NULL:false: 20:true: NULL:false: NULL:false: NULL:false: NULL:false: 20:true: 2",
    "NULL:false: NULL:false: NULL:false: NULL:false: NULL:false: 30:true: NULL:false: NULL:false: NULL:false: NULL:false: 30:true: 1",
  ].join("; ");
  assert.equal(got, want);
});

// An argument value the kernel reads is kept for the partition and charged to the query's memory, so
// a statement memory limit stops a kernel that reads every row's large argument (54P05) while one
// that reads none runs under it.
test("host window argument values charge query memory", () => {
  const s = createMemoryDatabase({ environment: probeWindowEnv(() => {}) }).session({
    maxQueryMemoryBytes: 256n << 10n,
  });
  s.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
  s.execute("INSERT INTO t SELECT g FROM generate_series(1, 100) AS g");
  assert.equal(joined(s, "SELECT max(r) FROM (SELECT stopper() OVER () AS r FROM t) AS q"), "99");
  assert.equal(
    codeOf(() => joined(s, "SELECT reader(repeat('x', 10000) || id::text) OVER () FROM t")),
    "54P05",
  );
});

// A statement cancelled during a window kernel's call stops after it with 57014; the kernel is not
// called again.
test("a host window function's statement cancelled between rows", () => {
  let calls = 0;
  let cancelled = false;
  const s = createMemoryDatabase({
    environment: probeWindowEnv((pos) => {
      calls++;
      if (pos === 4) cancelled = true;
    }),
  }).session();
  s.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
  s.execute("INSERT INTO t SELECT g FROM generate_series(1, 1000) AS g");
  const code = codeOf(() =>
    withCancellation(
      () => cancelled,
      () => s.execute("CREATE TABLE sink AS SELECT stopper() OVER () FROM t"),
    ),
  );
  assert.equal(code, "57014");
  assert.equal(calls, 5);
});
