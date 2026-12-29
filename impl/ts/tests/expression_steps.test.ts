import assert from "node:assert/strict";
import { test } from "node:test";
import { Meter } from "../src/cost.ts";
import { evalExpr, evalExprSteps } from "../src/eval.ts";
import {
  Engine,
  EMPTY_CTE_CTX,
  type EvalEnv,
  type QueryPlan,
  type RExpr,
} from "../src/executor.ts";
import { ioSteps, runAsync, runSync, type Steps } from "../src/execution.ts";
import { makePage, resolveUnfetchedSelfSteps, textCharactersSteps } from "../src/format.ts";
import { lz4Compress } from "../src/lz4.ts";
import { TextLength } from "../src/whole_fold.ts";
import {
  CHARACTER_BYTES_PER_BLOCK,
  CHARACTER_CONTINUATIONS_PER_BLOCK,
  COSTS,
} from "../src/costs.ts";
import { compileLaneFilter, laneKeepSteps, ScratchRow } from "../src/span_filter.ts";
import type { PNode } from "../src/pmap.ts";
import { StmtRng } from "../src/seam.ts";
import { intValue, textValue, type UnfetchedPager, type Value } from "../src/value.ts";
import { plainCap } from "../src/cap.ts";

const PLAIN_CAP = plainCap(256);

function environment(): EvalEnv {
  const engine = new Engine();
  return {
    params: [],
    outer: [],
    environment: engine.session.environment,
    rng: new StmtRng(),
    ctes: EMPTY_CTE_CTX,
    exec: engine,
    runSubquery() {
      throw new Error("unexpected synchronous subquery");
    },
  };
}

function externalText(text: string, pager: UnfetchedPager): Value {
  const bytes = new TextEncoder().encode(text);
  return {
    kind: "unfetched",
    ref: {
      form: 0x02,
      firstPage: 7,
      storedLen: bytes.length,
      rawLen: bytes.length,
      comp: undefined,
      ty: { cols: [{ kind: "scalar", scalar: "text" }], idx: 0 },
      paging: pager,
    },
  };
}

function textPages(text: string): Map<number, Uint8Array> {
  const bytes = new TextEncoder().encode(text);
  const pages = new Map<number, Uint8Array>();
  for (let start = 0, page = 7; start < bytes.length; start += 240, page++) {
    const slab = bytes.subarray(start, Math.min(start + 240, bytes.length));
    pages.set(
      page,
      makePage(256, 4, slab.length, start + slab.length < bytes.length ? page + 1 : 0, slab),
    );
  }
  return pages;
}

test("an expression resumes its overflow read without replaying an earlier subquery", async () => {
  const text = "overflow value ".repeat(60);
  const pages = textPages(text);
  const reads: number[] = [];
  let release!: () => void;
  const gate = new Promise<void>((resolve) => {
    release = resolve;
  });
  const readBlock = (index: number): Uint8Array => pages.get(index)!;
  const pager: UnfetchedPager = {
    cap: () => PLAIN_CAP,
    *readBodySteps(index): Steps<Uint8Array> {
      return yield* ioSteps(
        () => readBlock(index),
        async () => {
          reads.push(index);
          if (index === 7) await gate;
          return pages.get(index)!;
        },
      );
    },
  };
  let calls = 0;
  const env = environment();
  // The callback intentionally owns plan evaluation, just as a correlated executor does.
  const plan = {} as QueryPlan;
  // biome-ignore lint/correctness/useYield: this test implements the subquery step interface with an immediate result.
  env.runSubquerySteps = function* (actual, outer) {
    assert.equal(actual, plan);
    assert.equal(outer.length, 1);
    calls++;
    return {
      columnNames: ["v"],
      columnTypes: [{ kind: "int", ty: "i64" }],
      rows: [[intValue(9n)]],
      cost: 3n,
    };
  };
  const expr: RExpr = {
    kind: "row",
    fields: [
      { kind: "subquery", plan, subKind: "scalar", lhs: null, negated: false, rowValued: false },
      { kind: "column", index: 0 },
    ],
  };
  const row = [externalText(text, pager)];
  const meter = new Meter();
  const result = runAsync(evalExprSteps(expr, row, env, meter));
  assert.equal(calls, 1);
  assert.deepEqual(reads, [7]);
  release();
  assert.deepEqual(await result, { kind: "composite", fields: [intValue(9n), textValue(text)] });
  assert.equal(calls, 1);
  assert.deepEqual(reads, [...pages.keys()]);
  const syncMeter = new Meter();
  assert.deepEqual(evalExpr(expr, row, env, syncMeter), {
    kind: "composite",
    fields: [intValue(9n), textValue(text)],
  });
  assert.equal(meter.accrued, syncMeter.accrued);
});

test("short-circuit expressions do not issue reads for an untouched deferred value", async () => {
  const pager: UnfetchedPager = {
    cap: () => PLAIN_CAP,
    // biome-ignore lint/correctness/useYield: this step-interface implementation fails if the untouched branch is reached.
    *readBodySteps(): Steps<Uint8Array> {
      throw new Error("untouched value read asynchronously");
    },
  };
  const expr: RExpr = {
    kind: "coalesce",
    args: [
      { kind: "constText", value: "first" },
      { kind: "column", index: 0 },
    ],
    coerceDecimal: false,
  };
  assert.deepEqual(
    await runAsync(evalExprSteps(expr, [externalText("later", pager)], environment(), new Meter())),
    textValue("first"),
  );
});

test("deferred character counts share one read per record and expand only non-ASCII blocks", async () => {
  let reads = 0;
  let expansions = 0;
  let block = new Uint8Array(0);
  const pager: UnfetchedPager = {
    cap: () => PLAIN_CAP,
    *readBodySteps(): Steps<Uint8Array> {
      reads++;
      return yield* ioSteps(() => makePage(256, 4, block.length, 0, block));
    },
    textScratch() {
      expansions++;
      return new Uint8Array(4096);
    },
  };
  function input(bytes: Uint8Array): Value {
    block = new Uint8Array(lz4Compress(bytes));
    return {
      kind: "unfetched",
      ref: {
        form: 4,
        firstPage: 7,
        storedLen: block.length,
        rawLen: bytes.length,
        comp: undefined,
        ty: { cols: [{ kind: "scalar", scalar: "text" }], idx: 0 },
        paging: pager,
      },
    };
  }
  const reader = new TextLength(0);
  const m = new Meter(10000n);
  let row = 0;
  for (const text of ["abcd".repeat(300), "\uFEFF世🐈a".repeat(200)]) {
    const bytes = new TextEncoder().encode(text);
    const values = [input(bytes)];
    const characters = [...text].length;
    const blocks =
      Math.floor(bytes.length / CHARACTER_BYTES_PER_BLOCK) +
      Math.floor((bytes.length - characters) / CHARACTER_CONTINUATIONS_PER_BLOCK);
    const cost = COSTS.operatorEval + COSTS.valueBlock * BigInt(blocks);
    for (let i = 0; i < 2; i++) {
      const before = m.accrued;
      const value = await runAsync(reader.read(values, row, m)!);
      assert.deepEqual(value, intValue(BigInt(characters)));
      assert.equal(m.accrued - before, cost);
    }
    assert.equal(reads, row + 1);
    assert.equal(expansions, row);
    row++;
  }
  const invalid = input(Uint8Array.of(0x41, 0xed, 0xa0, 0x80));
  await assert.rejects(runAsync(reader.read([invalid], row, m)!), /XX001/);
  block = Uint8Array.of(0x10, 65, 0, 0, 0);
  await assert.rejects(runAsync(reader.read([invalid], row, m)!), /XX001/);
});

test("compressed character counts validate UTF-8 across partial LZ4 periods", () => {
  const encoder = new TextEncoder();
  const scratch = new Uint8Array(512).fill(0xff);
  const pager: UnfetchedPager = {
    cap: () => PLAIN_CAP,
    textScratch: () => scratch.subarray(1),
    readBodySteps(): Steps<Uint8Array> {
      throw new Error("inline block must not read a page");
    },
  };
  const count = (comp: Uint8Array, rawLen: number) =>
    runSync(
      textCharactersSteps({
        form: 3,
        firstPage: 0,
        storedLen: comp.length,
        rawLen,
        comp,
        ty: { cols: [{ kind: "scalar", scalar: "text" }], idx: 0 },
        paging: pager,
      }),
    );

  // Hand-built literal / overlapping match / literal blocks. Every split
  // ends at a different byte of the final period, including inside scalars.
  const prefix = "\uFEFF/";
  const period = "\uFEFFé😀";
  const suffix = "\uFEFF";
  const seed = encoder.encode(prefix + period);
  const unit = encoder.encode(period);
  const expected = prefix + period.repeat(24) + suffix;
  const raw = encoder.encode(expected);
  for (let split = 0; split < unit.length; split++) {
    const tail = [...unit.subarray(split), ...encoder.encode(suffix)];
    const block = Uint8Array.of(
      (seed.length << 4) | 15,
      ...seed,
      unit.length,
      0,
      22 * unit.length + split - 19,
      tail.length << 4,
      ...tail,
    );
    assert.equal(count(block, raw.length), [...expected].length);
    assert.deepEqual(scratch.subarray(1, 1 + raw.length), raw);
    assert.equal(scratch[0], 0xff);
    assert.equal(scratch[1 + raw.length], 0xff);
    assert.throws(() => count(block, raw.length - 1), /XX001/);
    assert.throws(() => count(block.subarray(0, -1), raw.length), /XX001/);
    for (const i of [1, 1 + seed.length - unit.length, block.length - 1]) {
      const bad = block.slice();
      bad[i] = 0xff;
      assert.throws(() => count(bad, raw.length), /XX001/);
    }
  }

  // The match and its source both start inside a four-byte scalar.
  // Only the full decoded region is a valid UTF-8 string.
  const scalar = encoder.encode("😀");
  for (let split = 1; split < scalar.length; split++) {
    const block = Uint8Array.of(
      ((4 + split) << 4) | 15,
      ...scalar,
      ...scalar.subarray(0, split),
      4,
      0,
      160 - 19,
      (4 - split) << 4,
      ...scalar.subarray(split),
    );
    assert.equal(count(block, 168), 42);
    block[1] = 0xff;
    assert.throws(() => count(block, 168), /XX001/);
  }
});

test("cancellation after an awaited overflow page prevents later page reads", async () => {
  const text = "large ".repeat(100);
  const pages = textPages(text);
  const reads: number[] = [];
  let canceled = false;
  const readBlock = (_index: number): Uint8Array => {
    throw new Error("async read unexpectedly used synchronous adapter");
  };
  const pager: UnfetchedPager = {
    cap: () => PLAIN_CAP,
    *readBodySteps(index): Steps<Uint8Array> {
      return yield* ioSteps(
        () => readBlock(index),
        async () => {
          reads.push(index);
          await Promise.resolve();
          canceled = true;
          return pages.get(index)!;
        },
      );
    },
  };
  const value = externalText(text, pager);
  assert.equal(value.kind, "unfetched");
  if (value.kind !== "unfetched") throw new Error("expected deferred fixture");
  await assert.rejects(
    runAsync(resolveUnfetchedSelfSteps(value.ref), { check: () => canceled }),
    (error: unknown) =>
      error instanceof Error &&
      "code" in error &&
      typeof error.code === "function" &&
      error.code() === "57014",
  );
  assert.deepEqual(reads, [7]);
});

test("columnar predicates suspend on deferred columns and reuse the resumed value", async () => {
  const text = "columnar ".repeat(50);
  const pages = textPages(text);
  const reads: number[] = [];
  const readBlock = (_index: number): Uint8Array => {
    throw new Error("columnar read used synchronous adapter");
  };
  const pager: UnfetchedPager = {
    cap: () => PLAIN_CAP,
    *readBodySteps(index): Steps<Uint8Array> {
      return yield* ioSteps(
        () => readBlock(index),
        async () => {
          reads.push(index);
          await Promise.resolve();
          return pages.get(index)!;
        },
      );
    },
  };
  const node: PNode = {
    keys: [new Uint8Array([1])],
    vals: [[externalText(text, pager)]],
    weights: [1],
    children: [],
    page: 0,
  };
  const env = environment();
  const expr: RExpr = {
    kind: "compare",
    op: "eq",
    lhs: { kind: "column", index: 0 },
    rhs: { kind: "constText", value: text },
    collation: null,
  };
  const filter = compileLaneFilter(expr, [{ kind: "scalar", scalar: "text" }], [true], env);
  const scratch = new ScratchRow(1);
  assert.equal(await runAsync(laneKeepSteps(filter, node, 0, scratch, env, new Meter())), true);
  assert.deepEqual(reads, [...pages.keys()]);
  assert.deepEqual(await runAsync(scratch.readSteps(node, 0, 0)), textValue(text));
  assert.deepEqual(reads, [...pages.keys()]);
  // A plain filter fills scratch with a deferred reference. Its ordinary
  // expression read and subsequent direct operands share one resolution.
  scratch.nextRecord();
  scratch.fill(node, 0, [0]);
  const operand: RExpr = { kind: "column", index: 0 };
  const value = await runAsync(evalExprSteps(operand, scratch.vals, env, new Meter()));
  assert.deepEqual(value, textValue(text));
  assert.equal(scratch.readNow(node, 0, 0), value);
  assert.deepEqual(reads, [...pages.keys(), ...pages.keys()]);
  assert.equal(node.vals[0]![0]!.kind, "unfetched");
  scratch.nextRecord();
  assert.equal(scratch.readNow(node, 0, 0), undefined);
  assert.deepEqual(await runAsync(scratch.readSteps(node, 0, 0)), value);
  assert.equal(scratch.readNow(node, 0, 0)?.kind, "text");
  assert.equal(reads.length, 3 * pages.size);
});
