// Common table expressions — `WITH [RECURSIVE] name [(cols)] AS [NOT] MATERIALIZED (query) [, …]
// <query>` (spec/design/cte.md, spec/design/recursive-cte.md). The row/name/error assertions and the
// inline/materialize cost contract live in the shared conformance corpus
// (spec/conformance/suites/cte/*.test). What remains here is what the corpus cannot express: the
// MATERIALIZED / NOT MATERIALIZED hint cost split (43/41), and — for WITH RECURSIVE — the
// cost-ceiling termination of a non-terminating recursion (54P01) and the inert materialization hint.

import assert from "node:assert/strict";
import { test } from "node:test";
import { EngineError, type Session } from "../src/tooling.ts";
import { integerBlockWriter, type FloatLane, type IntegerBlocks } from "../src/integer_cte.ts";
import { INTEGER_BATCH, NULL_INTEGER } from "../src/integer_pipeline.ts";
import { type Handle, dbWith, queryOutcome } from "./util.ts";
import { memDb } from "./mem_db.ts";

// A 3-row, single-node table t(id, n) = {(1,10),(2,20),(3,30)}.
function t3(): Session {
  return dbWith([
    "CREATE TABLE t (id i32 PRIMARY KEY, n i32)",
    "INSERT INTO t VALUES (1, 10), (2, 20), (3, 30)",
  ]);
}

function cost(db: Handle, sql: string): bigint {
  return queryOutcome(db, sql).cost;
}

test("sealed integer blocks own selected slots across windows and share aliases", () => {
  const result: IntegerBlocks = { blocks: [], rowBytes: 128, length: 0 };
  const x = Float64Array.from({ length: INTEGER_BATCH }, (_, i) => i);
  const y = x.slice();
  const writer = integerBlockWriter(result, [y, x, y]);
  const rows = Uint8Array.from(x);
  writer.append(rows, INTEGER_BATCH - 2);
  x.fill(NULL_INTEGER);
  y.fill(-1);
  y[5] = 100;
  writer.append(Uint8Array.of(0, 5, 8, 18, 35), 5);
  writer.seal();
  x.fill(0);
  y.fill(0);
  assert.equal(result.length, INTEGER_BATCH + 3);
  assert.deepEqual(result.aliases, [0, 1, 0]);
  assert.deepEqual(
    result.blocks.map((b) => b[0]!.length),
    [INTEGER_BATCH, 3],
  );
  for (const [a, b, c] of result.blocks) {
    assert.equal(a, c);
    assert.notEqual(a, b);
    assert.notEqual(a!.buffer, y.buffer);
    assert.notEqual(b!.buffer, x.buffer);
  }
  assert.deepEqual([...result.blocks[0]![0]!.slice(-3)], [INTEGER_BATCH - 3, -1, 100]);
  assert.deepEqual([...result.blocks[1]![1]!], [NULL_INTEGER, NULL_INTEGER, NULL_INTEGER]);
});

test("sealed mixed blocks keep independent validity through compaction and a split tail", () => {
  const a: FloatLane = { kind: "float", width: "f32", missing: [] };
  const b: FloatLane = { kind: "float", width: "f64", missing: [] };
  const data: IntegerBlocks = {
    blocks: [],
    rowBytes: 128,
    length: 0,
    mixed: { lanes: [a, undefined, b], payload: 0 },
  };
  const x = new Float64Array(INTEGER_BATCH).fill(Number.NaN);
  const ids = Float64Array.from({ length: INTEGER_BATCH }, (_, i) => i);
  const y = new Float64Array(INTEGER_BATCH).fill(Number.POSITIVE_INFINITY);
  const mx = new Uint8Array(INTEGER_BATCH);
  const my = new Uint8Array(INTEGER_BATCH);
  const writer = integerBlockWriter(
    data,
    [x, ids, y],
    [{ width: "f32", missing: mx }, undefined, { width: "f64", missing: my }],
  );
  writer.append(Uint8Array.from(ids), INTEGER_BATCH - 2);
  mx[2] = mx[17] = 1;
  my[9] = 1;
  writer.append(Uint8Array.of(2, 5, 9, 17), 4);
  writer.seal();
  mx.fill(0);
  my.fill(0);
  assert.equal(a.missing[0]![INTEGER_BATCH - 2], 1);
  assert.equal(b.missing[0], undefined);
  assert.deepEqual([...a.missing[1]!.subarray(0, 2)], [0, 1]);
  assert.deepEqual([...b.missing[1]!.subarray(0, 2)], [1, 0]);
  assert.deepEqual([...data.blocks[1]![1]!], [9, 17]);
  assert.ok(Number.isNaN(data.blocks[1]![0]![0]));
  assert.equal(data.blocks[1]![2]![1], Number.POSITIVE_INFINITY);
});

test("MATERIALIZED / NOT MATERIALIZED hints force the mode", () => {
  const db = t3();
  // MATERIALIZED forces a single-reference CTE to buffer: body once (7) + 9 scan + 24 order + 3
  // row_produced = 43.
  assert.strictEqual(
    cost(db, "WITH c AS MATERIALIZED (SELECT id FROM t) SELECT id FROM c ORDER BY id"),
    43n,
  );
  // NOT MATERIALIZED forces a two-reference CTE to inline (each reference re-runs the body): two
  // bodies (2x7) + 9 nested pairs (9x2) + 9 row_produced = 41 (vs the materialized 52).
  assert.strictEqual(
    cost(
      db,
      "WITH c AS NOT MATERIALIZED (SELECT id FROM t) SELECT a.id, b.id FROM c a CROSS JOIN c b",
    ),
    41n,
  );
});

// A non-terminating recursion (UNION ALL with no stopping predicate) is bounded by the cost ceiling.
// Each iteration is cheap (a 1-row working table), so this trips 54P01 ONLY through the CONTINUOUS
// cross-iteration meter (recursive-cte.md §5) — the untrusted-query safety mechanism doing real
// work. A per-iteration meter would never fire here, so the corpus cannot express it.
test("WITH RECURSIVE unbounded recursion aborts at the cost ceiling", () => {
  const db = memDb().session();
  db.setMaxCost(1000n);
  assert.throws(
    () =>
      db.execute("WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM c) SELECT n FROM c"),
    (e: unknown) => e instanceof EngineError && e.code === "54P01",
    "an unbounded recursion must abort 54P01, not loop forever",
  );
});

// A recursion whose total cost fits under the ceiling runs to completion (the ceiling bounds the
// actual accrued cost); the 5-row counter accrues 49 (the corpus cost contract).
test("WITH RECURSIVE under the ceiling succeeds", () => {
  const db = memDb().session();
  db.setMaxCost(1000n);
  assert.strictEqual(
    cost(
      db,
      "WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM c WHERE n < 5) SELECT n FROM c",
    ),
    49n,
  );
});

// A recursive CTE is ALWAYS materialized — NOT MATERIALIZED is inert (recursive-cte.md §1), so a
// single-reference recursive CTE still iterates to a fixpoint (3 rows, cost 53) rather than inlining.
test("WITH RECURSIVE materialization hint is inert", () => {
  const db = memDb().session();
  for (const hint of ["", "MATERIALIZED ", "NOT MATERIALIZED "]) {
    const r = queryOutcome(
      db,
      `WITH RECURSIVE c(n) AS ${hint}(SELECT 1 UNION ALL SELECT n + 1 FROM c WHERE n < 3) SELECT n FROM c ORDER BY n`,
    );
    assert.equal(r.kind, "query", `hint ${JSON.stringify(hint)} kind`);
    if (r.kind !== "query") throw new Error("unreachable");
    assert.strictEqual(r.rows.length, 3, `hint ${JSON.stringify(hint)} rows`);
    assert.strictEqual(r.cost, 53n, `hint ${JSON.stringify(hint)} cost`);
  }
});
