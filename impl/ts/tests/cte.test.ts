// Common table expressions — `WITH [RECURSIVE] name [(cols)] AS [NOT] MATERIALIZED (query) [, …]
// <query>` (spec/design/cte.md, spec/design/recursive-cte.md). The row/name/error assertions and the
// inline/materialize cost contract live in the shared conformance corpus
// (spec/conformance/suites/cte/*.test). What remains here is what the corpus cannot express: the
// MATERIALIZED / NOT MATERIALIZED hint cost split (43/41), and — for WITH RECURSIVE — the
// cost-ceiling termination of a non-terminating recursion (54P01) and the inert materialization hint.

import assert from "node:assert/strict";
import { test } from "node:test";
import { createMemoryDatabase, EngineError, Environment, type Session } from "../src/tooling.ts";
import { registerLayouts } from "../src/hostext/layouts.ts";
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

test("owned host columns share sealed bodies without exposing writable aliases or numeric ordinals", () => {
  const environment = registerLayouts(Environment.builder()).build();
  const db = createMemoryDatabase({ environment });
  const s = db.session({
    maxCost: 500000n,
    lifetimeMaxCost: 5000000n,
    maxQueryMemoryBytes: 1n << 20n,
    capturePaths: true,
  });
  try {
    s.execute("CREATE TABLE t(id i32 PRIMARY KEY, a rawbytes, b icase, c opaque)");
    s.execute(
      "INSERT INTO t VALUES (1,'\\x00ff','X',''), (2,'\\x','x',NULL),(3,NULL,'Y','ok'), (4,'\\x00ff','y','ok')",
    );
    const prefix = "WITH d AS MATERIALIZED (SELECT id,a,a AS other,b,c FROM t) ";
    const read = (sql: string) => {
      const q = s.query(prefix + sql);
      const rows = [...q];
      q.close();
      return { rows, paths: q.stats.paths.map((p) => p.path) };
    };
    // Opaque and custom-key bodies can supply validity. Only binary
    // equality can group using the original bytes.
    const counts = read("SELECT count(a),count(other),count(b),count(c) FROM d");
    assert(counts.paths.includes("aggregate/typed"));
    assert.deepEqual(
      counts.rows[0]?.map((v) => v.kind === "int" && v.int),
      [3n, 3n, 4n, 3n],
    );
    const binary = read("SELECT a,count(*) FROM d GROUP BY a");
    assert(binary.paths.includes("group/typed"));
    assert.equal(binary.rows.length, 3);
    const folded = read("SELECT count(*) FROM d GROUP BY b");
    assert(!folded.paths.includes("group/typed"));
    assert.equal(folded.rows.length, 2);
    const { rows } = read("SELECT a,other,b,c,row_number() OVER (ORDER BY id) FROM d ORDER BY id");
    const [a, other, b, c] = rows[0]!;
    assert(
      a?.kind === "host" && other?.kind === "host" && b?.kind === "host" && c?.kind === "host",
    );
    assert.deepEqual(
      [a.type, other.type, b.type, c.type],
      ["rawbytes", "rawbytes", "icase", "opaque"],
    );
    assert.deepEqual(a.body, Uint8Array.of(0, 255));
    a.body![0] = 9;
    assert.deepEqual(other.body, Uint8Array.of(0, 255));
    const empty = rows[1]![0]!;
    assert(empty.kind === "host" && empty.body?.length === 0);
    assert.equal(rows[2]![0]!.kind, "null");
  } finally {
    s.close();
    db.close();
  }
});

test("sealed projections preserve text extrema and wide decimal scale across reader bindings", () => {
  const db = createMemoryDatabase({ environment: registerLayouts(Environment.builder()).build() });
  const s = db.session({
    maxCost: 500000n,
    lifetimeMaxCost: 5000000n,
    maxQueryMemoryBytes: 1n << 20n,
    capturePaths: true,
  });
  try {
    s.execute("CREATE TABLE t(id i32 PRIMARY KEY,k i32,l label,v i64,t text,d numeric(28,4))");
    s.execute(
      "INSERT INTO t VALUES (1,1,'é',1,'漢',1234567890123456789.1234),(2,1,'é',2,'',-1234567890123456789.1233),(3,1,NULL,3,NULL,NULL)",
    );
    const run = (sql: string) => {
      const q = s.query(sql);
      const rows = [...q];
      q.close();
      assert(
        q.stats.paths.some((p) => p.path === "group/typed"),
        sql,
      );
      return rows[0]!;
    };
    const [sum, avg, total] = run(
      "WITH c AS MATERIALIZED (SELECT d,t,l,v,k FROM t) SELECT sum(d),avg(d),sum(lane_scale(v,3)) FROM c GROUP BY k",
    );
    assert(sum?.kind === "decimal" && avg?.kind === "decimal" && total?.kind === "decimal");
    assert.equal(sum.dec.render(), "0.0001");
    assert.equal(total.dec.render(), "18");
    assert.equal(Number(avg.dec.render()), 0.00005);
    for (const input of ["k,t,d", "k,t,d+d AS d"]) {
      const [lo, hi, max] = run(
        `WITH c AS MATERIALIZED (SELECT ${input} FROM t) SELECT min(t),max(t),max(d) FROM c GROUP BY k`,
      );
      assert(lo?.kind === "text" && hi?.kind === "text" && max?.kind === "decimal");
      assert.equal(lo.text, "");
      assert.equal(hi.text, "漢");
      assert.equal(
        max.dec.render(),
        input === "k,t,d" ? "1234567890123456789.1234" : "2469135780246913578.2468",
      );
    }
  } finally {
    s.close();
    db.close();
  }
});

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
    floats: [a, undefined, b],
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
