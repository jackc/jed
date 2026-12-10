// Set-returning host functions and definitions (builtin-registration.md §3.4 item 1; extensibility.md
// §4.2.9) on the surface the corpus cannot express (CLAUDE.md §7): that a stream is pulled lazily and
// closed once (a LIMIT, a consumer that stops, a failure), cancellation between rows, a buffered
// call's rows charged to the query's memory, and the registration errors. The v79 function entry's
// bytes and corruption checks, and a file opened without a set definition's kernel, are in
// fileformat_golden.test.ts (set_function_table.jed). Behavior is the corpus's
// (types/host_set_returning_jed.test, types/create_function_set_jed.test). Mirrors
// impl/go/host_srf_test.go.

import assert from "node:assert/strict";
import { test } from "node:test";
import { withCancellation } from "../src/cancel.ts";
import {
  createMemoryDatabase,
  EngineError,
  Environment,
  type HostFunctionSpec,
  type HostKernel,
  type HostRows,
  type HostSetKernel,
  type KernelSpec,
  kernelType,
  type Session,
} from "../src/lib.ts";
import { intValue, render, type Value } from "../src/value.ts";

// Counts are a counting stream's Next and Close calls.
type Counts = { nexts: number; closes: number };

// countingRows is a stream of the integers 1 … n that counts its next and close calls; onNext, when
// set, runs before each row (it may cancel the statement).
function countingRows(n: bigint, c: Counts, onNext?: (i: bigint) => void): HostRows {
  let i = 0n;
  return {
    next: () => {
      c.nexts++;
      if (i >= n) return null;
      i++;
      onNext?.(i);
      return [intValue(i)];
    },
    close: () => {
      c.closes++;
    },
  };
}

// countingEnv registers count_up(i64) SETOF i64, whose streams count into c.
function countingEnv(c: Counts, onNext?: (i: bigint) => void): Environment {
  return Environment.builder()
    .registerFunction({
      name: "count_up",
      argTypes: ["i64"],
      result: "i64",
      setKernel: (_ctx, a) => countingRows(a[0]!.kind === "int" ? a[0]!.int : 0n, c, onNext),
    })
    .build();
}

// joined renders a query's rows as "v|v; v|v".
function joined(s: Session, sql: string): string {
  const out: string[] = [];
  for (const r of s.query(sql)) out.push(r.map(render).join("|"));
  return out.join("; ");
}

function codeOf(f: () => unknown): string {
  try {
    f();
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    throw e;
  }
  return "";
}

// A lone set function under LIMIT asks its 10^15-row stream for only the rows the window needs, a
// consumer that stops reading stops the stream, and the stream is closed exactly once either way; a
// count over the call buffers its rows and still closes the stream once.
test("a host set function streams lazily", () => {
  const c: Counts = { nexts: 0, closes: 0 };
  const s = createMemoryDatabase({ environment: countingEnv(c) }).session();
  assert.equal(joined(s, "SELECT * FROM count_up(1000000000000000) LIMIT 3"), "1; 2; 3");
  assert.deepEqual(c, { nexts: 3, closes: 1 });

  c.nexts = 0;
  c.closes = 0;
  assert.equal(
    joined(s, "SELECT * FROM count_up(1000000000000000) AS c WHERE c % 10 = 0 LIMIT 2 OFFSET 1"),
    "20; 30",
  );
  assert.deepEqual(c, { nexts: 30, closes: 1 });

  // A consumer that stops after two rows.
  c.nexts = 0;
  c.closes = 0;
  const rows = s.query("SELECT * FROM count_up(1000000000000000)");
  const it = rows[Symbol.iterator]();
  for (let i = 0; i < 2; i++) assert.equal(it.next().done, false, `row ${i + 1}`);
  rows.close();
  assert.deepEqual(c, { nexts: 2, closes: 1 });

  // Exhausted: n rows and the final next that ends the stream.
  c.nexts = 0;
  c.closes = 0;
  assert.equal(joined(s, "SELECT count(*) FROM count_up(5)"), "5");
  assert.deepEqual(c, { nexts: 6, closes: 1 });
});

// A statement cancelled while its set function streams stops at the next row with 57014, and the
// stream is closed.
test("a host set function's statement cancelled between rows", () => {
  const c: Counts = { nexts: 0, closes: 0 };
  let cancelled = false;
  const s = createMemoryDatabase({
    environment: countingEnv(c, (i) => {
      if (i === 5n) cancelled = true;
    }),
  }).session();
  const code = codeOf(() =>
    withCancellation(
      () => cancelled,
      () => s.execute("CREATE TABLE sink AS SELECT * FROM count_up(1000000)"),
    ),
  );
  assert.equal(code, "57014");
  assert.deepEqual(c, { nexts: 5, closes: 1 });
});

// A call a sort buffers admits each row to the query's memory, so a statement memory limit stops it
// (54P05); a streamed call holds no rows and runs under the same limit.
test("a buffered host set function's rows charge query memory", () => {
  const c: Counts = { nexts: 0, closes: 0 };
  const s = createMemoryDatabase({ environment: countingEnv(c) }).session({
    maxQueryMemoryBytes: 4096n,
  });
  assert.equal(
    codeOf(() => joined(s, "SELECT * FROM count_up(100000) AS c ORDER BY c DESC LIMIT 1")),
    "54P05",
  );
  assert.equal(c.closes, 1);
  let n = 0;
  for (const _ of s.query("SELECT * FROM count_up(100000)")) n++;
  assert.equal(n, 100000);
});

// ROWS below 1 or on a scalar function is 22023; a TABLE function's columns are named, distinct and of
// known concrete types (42P13, 42704, 0A000); a scalar function and a set function never share a name
// (42723); a set kernel's ROWS is checked as a function's.
test("host set function registration errors", () => {
  const none: HostSetKernel = () => null;
  const scalar: HostKernel = (_ctx, a: Value[]) => a[0]!;
  const set = (extra: Partial<HostFunctionSpec>): HostFunctionSpec => ({
    name: "s",
    argTypes: ["i64"],
    result: "i64",
    setKernel: none,
    ...extra,
  });
  const table = (
    columns: { name: string; type: string }[],
    extra: Partial<HostFunctionSpec> = {},
  ): HostFunctionSpec => set({ result: "record", columns, ...extra });
  const cases: [string, HostFunctionSpec, string][] = [
    ["ROWS 0", set({ rows: 0n }), "22023"],
    [
      "ROWS on a scalar function",
      { name: "s", argTypes: ["i64"], result: "i64", kernel: scalar, rows: 5n },
      "22023",
    ],
    ["no TABLE column", table([]), "42P13"],
    ["an unnamed TABLE column", table([{ name: "", type: "i64" }]), "42P13"],
    [
      "a repeated TABLE column",
      table([
        { name: "a", type: "i64" },
        { name: "a", type: "text" },
      ]),
      "42P13",
    ],
    ["an unknown TABLE column type", table([{ name: "a", type: "nosuch" }]), "42704"],
    [
      "a polymorphic TABLE column",
      table([{ name: "a", type: "anyelement" }], { argTypes: ["anyelement"] }),
      "0A000",
    ],
    [
      "a set function",
      table(
        [
          { name: "a", type: "i64" },
          { name: "b", type: "text" },
        ],
        { rows: 3n },
      ),
      "",
    ],
  ];
  for (const [what, spec, code] of cases) {
    assert.equal(
      codeOf(() => Environment.builder().registerFunction(spec)),
      code,
      what,
    );
  }
  const b = Environment.builder();
  b.registerFunction(set({}));
  assert.equal(
    codeOf(() =>
      b.registerFunction({ name: "s", argTypes: ["text"], result: "text", kernel: scalar }),
    ),
    "42723",
    "a scalar function beside a set function",
  );
  assert.equal(
    codeOf(() => b.registerFunction(set({ argTypes: ["text"], result: "text" }))),
    "",
    "a second set function of the name",
  );
  const k = (extra: Partial<KernelSpec>): KernelSpec => ({
    name: "t.example/k.s",
    args: [kernelType("i64")],
    result: kernelType("i64"),
    setKernel: none,
    ...extra,
  });
  const kernelCases: [string, KernelSpec, string][] = [
    ["a set kernel ROWS 0", k({ rows: 0n }), "22023"],
    ["ROWS on a scalar kernel", k({ setKernel: undefined, kernel: scalar, rows: 4n }), "22023"],
    [
      "a scalar record kernel",
      k({ setKernel: undefined, kernel: scalar, result: kernelType("record") }),
      "42P13",
    ],
    ["a record set kernel", k({ result: kernelType("record") }), ""],
  ];
  for (const [what, spec, code] of kernelCases) {
    assert.equal(
      codeOf(() => Environment.builder().registerKernel(spec)),
      code,
      what,
    );
  }
});
