// Parameter-sensitive ("custom") plans (spec/design/estimator.md §6.1). That a bound statement plans,
// estimates, and costs exactly like its literal twin is pinned for every core by the shared corpus
// (suites/params/custom_plans.test). These per-core tests pin the plan cache: a value-blind statement
// keeps one cached plan, a sensitive one re-plans as its value moves between statistics classes, and
// a memo hit equals fresh planning.

import assert from "node:assert/strict";
import { test } from "node:test";
import { Engine, execute, intValue, prepare, query, queryPrepared } from "../src/tooling.ts";
import type { Value } from "../src/value.ts";
import { boolValue, nullValue, render, textValue } from "../src/value.ts";
import { memDb } from "./mem_db.ts";

type PreparedLike = ReturnType<typeof prepare>;

function cacheOf(stmt: PreparedLike) {
  return stmt.scHolder.cache;
}

function run(db: Engine, sql: string, params: Value[] = []): { rows: Value[][]; cost: bigint } {
  const cursor = query(db, sql, params);
  const rows: Value[][] = [];
  for (const r of cursor) rows.push(r);
  const cost = cursor.cost;
  cursor.close();
  return { rows, cost };
}

function drain(db: Engine, stmt: PreparedLike, params: Value[]): { rows: Value[][]; cost: bigint } {
  const cursor = queryPrepared(db, stmt, params);
  const rows: Value[][] = [];
  for (const r of cursor) rows.push(r);
  const cost = cursor.cost;
  cursor.close();
  return { rows, cost };
}

// 1000 items: cat is 1 for nine rows in ten (an MCV) and unique otherwise; tags holds the common tag
// 'a' on every row and the rare tag 'r<i>' on one. Both are indexed and analyzed.
function seed(): Engine {
  const db = new Engine();
  execute(db, "CREATE TABLE items (id i32 PRIMARY KEY, cat i32, tags text[])");
  execute(
    db,
    "INSERT INTO items SELECT CAST(g AS i32), " +
      "CAST(CASE WHEN g % 10 = 0 THEN g ELSE 1 END AS i32), " +
      "ARRAY['a', 'r' || CAST(g AS text)] FROM generate_series(1, 1000) AS g",
  );
  execute(db, "CREATE INDEX items_cat ON items (cat)");
  execute(db, "CREATE INDEX items_tags ON items USING gin (tags)");
  execute(db, "ANALYZE items");
  return db;
}

test("custom plans: a key lookup is planned once", () => {
  const db = seed();
  const stmt = prepare(db, "SELECT cat FROM items WHERE id = $1");
  const first = drain(db, stmt, [intValue(5n)]);
  assert.deepEqual(first.rows, [[intValue(1n)]]);
  const entry = cacheOf(stmt);
  assert.ok(entry !== null && !entry.sensitive, "a full-key equality is value-blind");
  const second = drain(db, stmt, [intValue(900n)]);
  assert.deepEqual(second.rows, [[intValue(900n)]]);
  assert.equal(second.cost, first.cost);
  assert.equal(cacheOf(stmt), entry, "the value-blind plan is reused");
  // A NULL binding takes its own custom plan (a known NULL proves no row) without disturbing the
  // cached one.
  assert.deepEqual(drain(db, stmt, [nullValue()]).rows, []);
  assert.equal(cacheOf(stmt), entry);
});

test("custom plans: a sensitive statement re-plans and memoizes", () => {
  const db = seed();
  const stmt = prepare(db, "SELECT id FROM items WHERE cat = $1");
  const common = drain(db, stmt, [intValue(1n)]);
  assert.equal(common.rows.length, 900);
  const entry = cacheOf(stmt)!;
  assert.ok(entry.sensitive);
  assert.equal(entry.memo.length, 1);
  const rare = drain(db, stmt, [intValue(70n)]);
  assert.deepEqual(rare.rows, [[intValue(70n)]]);
  assert.equal(entry.memo.length, 2);
  assert.ok(entry.resolved);
  assert.equal(entry.memo[1]!.sp.filter, entry.resolved.filter);
  assert.notEqual(
    entry.memo[1]!.sp.phys.relBounds[0]?.kind,
    entry.memo[0]!.sp.phys.relBounds[0]?.kind,
  );
  assert.equal(common.cost, run(db, "SELECT id FROM items WHERE cat = 1").cost);
  assert.equal(rare.cost, run(db, "SELECT id FROM items WHERE cat = 70").cost);
  // A memo hit equals fresh planning.
  const again = drain(db, stmt, [intValue(70n)]);
  assert.deepEqual(again.rows, rare.rows);
  assert.equal(again.cost, rare.cost);
  assert.equal(entry.memo.length, 2, "a memo hit adds nothing");
  for (let v = 0n; v < 20n; v++) drain(db, stmt, [intValue(1000n + v)]);
  assert.ok(entry.memo.length <= 8, "the memo is bounded");
  // A relevant estimator-input change replaces the entry and its memo.
  execute(db, "INSERT INTO items VALUES (5000, 70, ARRAY['a'])");
  assert.equal(drain(db, stmt, [intValue(70n)]).rows.length, 2);
  assert.notEqual(cacheOf(stmt), entry);
  assert.equal(cacheOf(stmt)!.memo.length, 1);
});

// The classification's soundness (estimator.md §6.1, "never the reverse"): a statement classified
// value-blind has one plan for every non-NULL binding, so its unbound EXPLAIN equals its EXPLAIN with
// values, estimates included.
test("custom plans: the value-blind classification is sound", () => {
  const db = seed();
  execute(db, "CREATE TABLE t2 (id i32 PRIMARY KEY, v i32, w text)");
  execute(
    db,
    "INSERT INTO t2 SELECT CAST(g AS i32), CAST(g % 7 AS i32), CAST(g AS text) FROM generate_series(1, 50) AS g",
  );
  execute(db, "CREATE INDEX t2_v ON t2 (v)");
  const i = (n: number) => intValue(BigInt(n));
  const cases: [string, Value[], boolean | null][] = [
    ["SELECT cat FROM items WHERE id = $1", [i(5)], false],
    ["SELECT id FROM items WHERE cat = $1", [i(70)], true],
    ["SELECT id FROM items WHERE id > $1", [i(990)], true],
    ["SELECT count(*) FROM items i JOIN items j ON i.id = j.cat WHERE i.id = $1", [i(70)], null],
    ["SELECT * FROM t2 WHERE v = $1", [i(3)], false],
    ["SELECT * FROM t2 WHERE v > $1", [i(3)], false],
    ["SELECT * FROM t2 WHERE v > $1 AND v < $2", [i(5), i(1)], true],
    ["SELECT * FROM t2 WHERE w = $1 OR v = $2", [textValue("4"), i(2)], null],
    ["SELECT * FROM t2 WHERE id = $1 AND v = $2", [i(4), i(4)], null],
    ["SELECT * FROM t2 WHERE v = $1 OR v = $2", [i(4), i(4)], null],
    ["SELECT CAST($1 AS i32) + id FROM t2 WHERE id = 3", [i(9)], false],
    ["SELECT * FROM t2 WHERE v = 2 AND $1 = TRUE", [boolValue(false)], true],
    ["SELECT * FROM t2 WHERE v BETWEEN $1 AND $2", [i(2), i(3)], null],
  ];
  for (const [sql, params, expect] of cases) {
    const stmt = prepare(db, sql);
    drain(db, stmt, params);
    const entry = cacheOf(stmt);
    assert.ok(entry !== null, `${sql}: no cache entry`);
    if (expect !== null) assert.equal(entry.sensitive, expect, `classification of ${sql}`);
    if (!entry.sensitive) {
      assert.deepEqual(
        run(db, `EXPLAIN ${sql}`).rows,
        run(db, `EXPLAIN ${sql}`, params).rows,
        `${sql} is classified value-blind`,
      );
    }
  }
});

// The partial-index prover reads a parameter premise only when the predicate mentions its operand
// (indexes.md §9.1, estimator.md §6.1): a key lookup on a table with a partial index stays
// value-blind, while a premise on the predicate's column makes the statement sensitive and each value
// plans its own proof.
test("custom plans: the partial-index prover reads parameters", () => {
  const db = new Engine();
  execute(db, "CREATE TABLE pp (id i32 PRIMARY KEY, amt i32, n i32)");
  execute(db, "INSERT INTO pp SELECT g, g % 50 - 10, g % 37 FROM generate_series(1, 400) AS g");
  execute(db, "INSERT INTO pp SELECT g, NULL, NULL FROM generate_series(1001, 3000) AS g");
  execute(db, "ANALYZE pp");
  execute(db, "CREATE INDEX pp_amt_pos ON pp (n) WHERE amt > 0");
  const lookup = prepare(db, "SELECT amt FROM pp WHERE id = $1");
  drain(db, lookup, [intValue(5n)]);
  assert.ok(!cacheOf(lookup)!.sensitive, "no predicate mentions id: value-blind");
  const stmt = prepare(db, "SELECT id FROM pp WHERE amt > $1 AND n = 7");
  const implied = drain(db, stmt, [intValue(30n)]);
  assert.ok(cacheOf(stmt)!.sensitive, "the prover read $1: sensitive");
  const notImplied = drain(db, stmt, [intValue(-5n)]);
  assert.ok(cacheOf(stmt)!.resolved);
  assert.deepEqual(implied, run(db, "SELECT id FROM pp WHERE amt > 30 AND n = 7"));
  assert.deepEqual(notImplied, run(db, "SELECT id FROM pp WHERE amt > -5 AND n = 7"));
  assert.ok(implied.cost < notImplied.cost, "only the implied value uses the index");
});

// A LIMIT / OFFSET count parameter is read at plan time (grammar.md §9), so it makes the statement
// parameter-sensitive: a prepared statement run with different counts never reuses a plan planned for
// another count, and a memo hit returns the rows of its own binding.
test("custom plans: a LIMIT / OFFSET parameter is sensitive", () => {
  const db = seed();
  const stmt = prepare(db, "SELECT id FROM items ORDER BY id LIMIT $1 OFFSET $2");
  const ids = (params: Value[]): string[] => drain(db, stmt, params).rows.map((r) => render(r[0]!));
  for (let i = 0; i < 2; i++) {
    assert.deepEqual(ids([intValue(2n), intValue(0n)]), ["1", "2"]);
    assert.deepEqual(ids([intValue(3n), intValue(10n)]), ["11", "12", "13"]);
    assert.deepEqual(ids([nullValue(), intValue(998n)]), ["999", "1000"]);
  }
  assert.equal(cacheOf(stmt)?.sensitive, true);
  assert.equal(cacheOf(stmt)?.resolved, undefined);
  assert.throws(
    () => drain(db, stmt, [intValue(-1n), intValue(0n)]),
    (e: unknown) => (e as { state?: string }).state === "invalid_row_count_in_limit_clause",
  );
});

// A subquery in a prepared INSERT ... VALUES slot plans with each execution's bound value
// (estimator.md §6.1): every run costs what its literal twin does, whichever value ran before it.
test("custom plans: an INSERT ... VALUES slot subquery plans per value", () => {
  const db = seed();
  execute(db, "CREATE TABLE picked (id i32 PRIMARY KEY)");
  const stmt = prepare(
    db,
    "INSERT INTO picked VALUES ((SELECT min(id) FROM items WHERE cat = $1))",
  );
  const literal = (v: string): bigint => {
    execute(db, "DELETE FROM picked");
    const { cost } = run(
      db,
      `INSERT INTO picked VALUES ((SELECT min(id) FROM items WHERE cat = ${v}))`,
    );
    execute(db, "DELETE FROM picked");
    return cost;
  };
  const common = literal("1");
  const rare = literal("70");
  assert.notEqual(common, rare, "the two values should plan differently");
  for (let i = 0; i < 2; i++) {
    for (const [v, want] of [
      [1n, common],
      [70n, rare],
    ] as const) {
      assert.equal(drain(db, stmt, [intValue(v)]).cost, want, `cat = ${v}`);
      execute(db, "DELETE FROM picked");
    }
  }
});

test("custom misses reuse resolution and independently choose and profile each scan", () => {
  const db = memDb();
  const s = db.session({
    capturePlan: true,
    capturePaths: true,
    maxCost: 1000000n,
    lifetimeMaxCost: 100000000n,
  });
  s.execute("CREATE TABLE events (id bigint PRIMARY KEY, tenant text, score bigint)");
  s.execute(
    "INSERT INTO events SELECT g, CASE WHEN g % 5 = 0 THEN 'a' ELSE 'b' END, g FROM generate_series(1,1000) AS g",
  );
  s.execute("CREATE INDEX by_score ON events (tenant, score)");
  s.execute("ANALYZE events");
  const sql =
    "SELECT id, score FROM events WHERE tenant=$1 AND score>$2 AND score<$3 ORDER BY score DESC LIMIT 10";
  const stmt = s.prepareStatement(sql);
  const check = (params: Value[]) => {
    const fresh = s.query(sql, params);
    const rows = [...fresh];
    fresh.close();
    const cursor = s.queryPrepared(stmt, params);
    assert.deepEqual([...cursor], rows);
    cursor.close();
    assert.ok(cursor.stats.plan.length > 0);
    assert.deepEqual(cursor.stats, fresh.stats);
  };
  const a = textValue("a");
  const b = textValue("b");
  const lo = intValue(1n);
  const hi = intValue(900n);
  check([a, lo, hi]);
  const entry = cacheOf(stmt)!;
  assert.ok(entry.resolved);
  // Another session can keep an unprofiled cursor open while the statement
  // chooses different plans and evicts the cursor's binding from its memo.
  const other = db.session({ maxCost: 1000000n, lifetimeMaxCost: 10000000n });
  const pending = other.queryPrepared(stmt, [b, lo, hi]);
  check([b, hi, lo]); // contradiction
  check([nullValue(), lo, hi]);
  check([a, lo, nullValue()]);
  for (let n = 50n; n < 65n; n++) check([b, lo, intValue(n)]);
  check([a, lo, hi]); // evicted
  check([a, lo, hi]); // exact memo hit
  assert.equal(cacheOf(stmt), entry);
  assert.equal(entry.memo.length, 8);
  for (const { sp } of entry.memo) assert.equal(sp.filter, entry.resolved.filter);
  const fresh = s.query(sql, [b, lo, hi]);
  assert.deepEqual([...pending], [...fresh]);
  pending.close();
  fresh.close();
  assert.equal(pending.cost, fresh.cost);
  other.close();
  for (const change of ["ANALYZE events", "DROP INDEX by_score"]) {
    const prior = cacheOf(stmt)!;
    s.execute(change);
    check([b, lo, hi]);
    check([a, lo, hi]);
    assert.notEqual(cacheOf(stmt)?.resolved, prior.resolved);
  }
  s.close();
});

test("custom plans reuse a frequency class and execute with the new binding", () => {
  const db = seed();
  execute(db, "CREATE TABLE ints (id bigint PRIMARY KEY, tags bigint[])");
  execute(db, "INSERT INTO ints SELECT g, ARRAY[0,g] FROM generate_series(1,1000) AS g");
  execute(db, "CREATE INDEX by_tag ON ints USING gin(tags)");
  execute(db, "ANALYZE ints");
  for (const [sql, entries] of [
    ["SELECT id FROM items WHERE cat = $1", 2],
    ["SELECT id FROM ints WHERE tags @> ARRAY[$1::bigint] ORDER BY id", 2],
    ["SELECT id FROM ints WHERE tags && ARRAY[$1::bigint] ORDER BY id", 2],
    ["SELECT id FROM ints WHERE tags @> ARRAY[$1::bigint] ORDER BY id LIMIT $1", 8],
    ["SELECT id FROM items WHERE cat = $1 AND $1 < 560", 8],
  ] as const) {
    const stmt = prepare(db, sql);
    for (const v of [510, 520, 530, 540, 550, 560, 570, 580, 590, 600]) {
      const bound = [intValue(BigInt(v))];
      assert.deepEqual(drain(db, stmt, bound), run(db, sql, bound));
    }
    assert.equal(cacheOf(stmt)!.memo.length, entries, sql);
    for (const v of [intValue(0n), intValue(1n), nullValue(), intValue(520n)])
      assert.deepEqual(drain(db, stmt, [v]), run(db, sql, [v]));
  }
});
