// A4 — variable-width columnar lanes + encoded-span predicates (spec/design/packed-leaf.md §11 Track
// A4). On a paged database a single-table aggregate or bare-column projection reads its touched
// variable-width columns in place: IS [NOT] NULL from the leaf's null directory, text/bytea =/<> as a
// byte compare against the stored span, array @>/<@/&& against the stored element bodies, and
// COUNT(col) from nullness alone; every other predicate (and every value a consumer needs) goes through
// the ordinary evaluator over resolved values. The oracle is the row path: the same session with a
// (never-reached) max_cost, which keeps the projection lane off, and the aggregate lane's attempt
// under a ceiling (cost.md §6.1) switched off. For every query shape both
// must agree on rows AND cost, over NULLs, empty values, embedded 0x00 bytes, multibyte text, NULL
// array elements, compressed and out-of-line values (which fall back to the evaluator), and a writer's
// uncommitted (Decoded) leaves. Mirrors Rust (tests/varwidth_lanes.rs) and Go
// (varwidth_lanes_test.go).

import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import type { ColType } from "../src/catalog.ts";
import { encodeValue } from "../src/format.ts";
import { arrayElementSpans } from "../src/span_filter.ts";
import { utf8CodePoints } from "../src/utf8_text.ts";
import { createDatabase, laneCeiling, openDatabase, type Session } from "../src/tooling.ts";
import { intValue, render, textValue, type Value } from "../src/value.ts";
import { queryOutcome } from "./util.ts";

const SEED = [
  "CREATE TABLE vt (id i32 PRIMARY KEY, n i32, s text, b bytea, tags text[], nums i32[], d decimal)",
  "INSERT INTO vt VALUES " +
    "(1, 1, 'a', '\\x00'::bytea, '{a,b}', '{1,2}', 1.5), " +
    "(2, 2, '', '\\x'::bytea, '{}', '{}', NULL), " +
    "(3, 3, NULL, NULL, NULL, NULL, 2.25), " +
    "(4, 4, 'é', '\\x6100'::bytea, '{é,NULL}', '{NULL,3}', 10), " +
    "(5, 5, 'ñandú', '\\x0000'::bytea, '{NULL}', '{-1}', -3.125), " +
    "(6, 6, 'a', '\\x61'::bytea, '{b,a,a}', '{3,3}', 0), " +
    "(7, 7, 'ab', '\\x6162'::bytea, '{{a,b},{c,NULL}}', '{{1,2},{3,4}}', 7)",
  // A compressed value set (large-values.md §13): a highly compressible text, bytea, and text array —
  // each falls back to the evaluator. Row 9 (incompressible, out of line) is built by the test.
  "INSERT INTO vt VALUES (8, 8, repeat('x', 30000), decode(repeat('ab', 9000), 'hex'), ARRAY[repeat('a', 9000), 'a'], '{5}', 1)",
  "INSERT INTO vt SELECT g, g % 7, 'v' || (g % 13)::text, NULL, ARRAY['t' || (g % 5)::text], ARRAY[(g % 4)::i32], NULL FROM generate_series(10, 400) g",
];

const QUERIES = [
  // Nullness atoms, COUNT(col).
  "SELECT count(*) FROM vt WHERE s IS NULL",
  "SELECT count(*) FROM vt WHERE s IS NOT NULL",
  "SELECT count(*) FROM vt WHERE tags IS NULL",
  "SELECT count(*) FROM vt WHERE d IS NOT NULL",
  "SELECT count(s), count(b), count(tags), count(nums), count(d) FROM vt",
  // The same filters also run on mixed packed and writer-replaced rows.
  "SELECT count(*),count(s) FROM vt WHERE 2 <= octet_length(s) AND bit_length(s) < 64",
  "SELECT sum(length(s)) FROM vt WHERE octet_length(s) <> 2",
  "SELECT n,count(*) FROM vt WHERE 8 < bit_length(s) GROUP BY n",
  "SELECT id FROM vt WHERE length(b) > 0 AND length(b) <= 2",
  // Text / bytea equality atoms (either operand order, empty, multibyte, embedded zero bytes).
  "SELECT count(*) FROM vt WHERE s = 'a'",
  "SELECT count(*) FROM vt WHERE 'a' = s",
  "SELECT count(*) FROM vt WHERE s <> 'a'",
  "SELECT count(*) FROM vt WHERE s = ''",
  "SELECT count(*) FROM vt WHERE s = 'é'",
  "SELECT count(*) FROM vt WHERE s = 'ñandú'",
  "SELECT count(*) FROM vt WHERE s = 'v3'",
  "SELECT count(*) FROM vt WHERE s <> 'v3'",
  "SELECT count(*) FROM vt WHERE b = '\\x00'::bytea",
  "SELECT count(*) FROM vt WHERE b = '\\x'::bytea",
  "SELECT count(*) FROM vt WHERE b = '\\x0000'::bytea",
  "SELECT count(*) FROM vt WHERE b <> '\\x6100'::bytea",
  // Array atoms (constant on either side; NULL elements; empty; multidimensional; ints).
  "SELECT count(*) FROM vt WHERE tags @> '{a}'::text[]",
  "SELECT count(*) FROM vt WHERE tags @> ARRAY['a']",
  "SELECT count(*) FROM vt WHERE tags @> ARRAY['a', 'b']",
  "SELECT count(*) FROM vt WHERE tags @> '{}'::text[]",
  "SELECT count(*) FROM vt WHERE tags @> ARRAY[NULL]::text[]",
  "SELECT count(*) FROM vt WHERE tags <@ '{a,b,é}'::text[]",
  "SELECT count(*) FROM vt WHERE tags && '{b,é,t1}'::text[]",
  "SELECT count(*) FROM vt WHERE '{a}'::text[] <@ tags",
  "SELECT count(*) FROM vt WHERE '{a,b,c}'::text[] @> tags",
  "SELECT count(*) FROM vt WHERE tags @> '{c}'::text[]",
  "SELECT count(*) FROM vt WHERE nums @> '{3}'::i32[]",
  "SELECT count(*) FROM vt WHERE nums && '{1,-1}'::i32[]",
  "SELECT count(*) FROM vt WHERE nums <@ '{1,2,3}'::i32[]",
  // Inline, compressed and external arrays, with both cardinality and a predicate.
  "SELECT sum(cardinality(tags)), count(cardinality(nums)) FROM vt",
  "SELECT min(cardinality(nums)), max(cardinality(nums)) FROM vt WHERE tags && '{a,b}'::text[]",
  // Mixed: atoms beside generic predicates, OR / NOT (generic), short-circuit order.
  "SELECT count(*) FROM vt WHERE s = 'a' AND n > 1",
  "SELECT count(*) FROM vt WHERE n > 1 AND s = 'a' AND tags @> '{a}'::text[]",
  "SELECT count(*) FROM vt WHERE s IS NULL OR n = 2",
  "SELECT count(*) FROM vt WHERE NOT (s = 'a')",
  "SELECT count(*) FROM vt WHERE s LIKE 'v1%' AND b IS NULL",
  "SELECT count(*) FROM vt WHERE length(s) > 100",
  // Aggregates that resolve values.
  "SELECT max(s), min(s) FROM vt",
  "SELECT max(s) FROM vt WHERE tags @> '{t2}'::text[]",
  "SELECT min(b), max(d) FROM vt",
  "SELECT n, count(tags) FROM vt GROUP BY n",
  "SELECT n, max(s) FROM vt WHERE s <> 'v1' GROUP BY n",
  // Projection lane: survivors only, variable-width projected columns, filter-only columns.
  "SELECT id, s FROM vt",
  "SELECT id, s, tags FROM vt WHERE s = 'a'",
  "SELECT tags, b FROM vt WHERE n = 4",
  "SELECT id FROM vt WHERE tags && '{a,é}'::text[]",
  "SELECT s, s FROM vt WHERE s IS NOT NULL AND id < 12",
  "SELECT id, s FROM vt WHERE length(s) > 100",
  "SELECT id, d FROM vt WHERE d IS NOT NULL",
  "SELECT id FROM vt WHERE id >= 5 AND s = 'v5'",
];

// run returns one query's rows (rendered, sorted — no query here has an ORDER BY) and cost.
function run(s: Session, sql: string, params: Value[]): { rows: string; cost: bigint } {
  const o = queryOutcome(s, sql, params);
  if (o.kind !== "query") throw new Error(`expected a query: ${sql}`);
  const rows = o.rows.map((r) => r.map((v) => render(v)).join("\x1f")).sort();
  return { rows: rows.join("\n"), cost: o.cost };
}

// check asserts the lane (unmetered) and the row path (a ceiling it never reaches) agree on rows and
// cost.
function check(s: Session, sql: string, params: Value[] = []): void {
  s.setMaxCost(0n);
  const lane = run(s, sql, params);
  s.setMaxCost(1n << 60n);
  laneCeiling.off = true;
  let row: { rows: string; cost: bigint };
  try {
    row = run(s, sql, params);
  } finally {
    laneCeiling.off = false;
    s.setMaxCost(0n);
  }
  assert.deepEqual(lane, row, `lane vs row path: ${sql}`);
}

function checkAll(s: Session): void {
  for (const q of QUERIES) check(s, q);
  // A bind parameter is a row-independent constant too.
  check(s, "SELECT count(*) FROM vt WHERE s = $1", [textValue("v4")]);
  check(s, "SELECT id FROM vt WHERE s <> $1 AND n = 3", [textValue("v3")]);
  check(s, "SELECT count(*) FROM vt WHERE nums @> ARRAY[$1::i32]", [intValue(2n)]);
}

test("variable-width lanes match the row path", () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-varwidth-lanes-"));
  try {
    const path = join(dir, "vt.jed");
    const filedb = createDatabase(path, { skipFsync: true });
    const seed = filedb.session();
    for (const sql of SEED) seed.execute(sql);
    seed.execute("CREATE TABLE packed_arrays (id i32 PRIMARY KEY, nums bigint[])");
    seed.execute(
      "INSERT INTO packed_arrays SELECT g, CASE WHEN g%7=0 THEN NULL WHEN g%7=1 THEN " +
        "'{}'::bigint[] ELSE ARRAY[g::bigint, (g%3)::bigint] END FROM generate_series(1,400) g",
    );
    // Incompressible text and a large text array, stored out of line (large-values.md §12).
    let x = 0x9e3779b97f4a7c15n;
    const mask = (1n << 64n) - 1n;
    const noise = (n: number): string => {
      let out = "";
      for (let i = 0; i < n; i++) {
        x ^= (x << 13n) & mask;
        x ^= x >> 7n;
        x ^= (x << 17n) & mask;
        out += String.fromCharCode(97 + Number(x % 26n));
      }
      return out;
    };
    const long = noise(30000);
    const elems = Array.from({ length: 700 }, () => noise(40));
    seed.execute(
      `INSERT INTO vt VALUES (9, 9, '${long}', NULL, '{${elems.join(",")}}', NULL, NULL)`,
    );
    filedb.close();

    const paged = openDatabase(path, { skipFsync: true });
    try {
      const profiled = paged.session({
        capturePlan: true,
        capturePaths: true,
        maxCost: 1000000n,
        lifetimeMaxCost: 10000000n,
      });
      // Changing a prepared bound must retain both the packed path and
      // the ordinary evaluator's short-circuit costs and attribution.
      const sized = profiled.prepareStatement(
        "SELECT count(*), count(s) FROM vt WHERE $1::bigint <= octet_length(s) AND bit_length(s) < $2::bigint",
      );
      for (const [lo, hi] of [
        [0n, 24n],
        [3n, 24n],
        [2n, 1n << 62n],
        [1n << 62n, 8n],
      ] as const) {
        const observe = () => {
          const r = profiled.queryPrepared(sized, [intValue(lo), intValue(hi)]);
          const rows = [...r];
          r.close();
          return { rows, cost: r.cost, plan: r.stats.plan, paths: r.stats.paths };
        };
        const fast = observe();
        const packed = fast.paths.find((p) => p.path === "aggregate/packed");
        assert.equal(packed?.rows, 400n);
        assert.equal(packed?.materializedRows, 0n);
        laneCeiling.off = true;
        try {
          assert.deepEqual({ ...fast, paths: [] }, { ...observe(), paths: [] });
        } finally {
          laneCeiling.off = false;
        }
      }
      for (const [sql, params] of [
        [
          "SELECT count(cardinality(nums)), sum(cardinality(nums)), min(cardinality(nums)), " +
            "max(cardinality(nums)) FROM packed_arrays",
          [],
        ],
        ["SELECT sum(cardinality(nums)) FROM vt WHERE nums @> ARRAY[$1::i32]", [intValue(2n)]],
      ] as const) {
        const stmt = profiled.prepareStatement(sql);
        const observe = () => {
          const r = profiled.queryPrepared(stmt, [...params]);
          const rows = [...r];
          r.close();
          return { rows, cost: r.cost, plan: r.stats.plan, paths: r.stats.paths };
        };
        const fast = observe();
        const path = params.length ? "aggregate/column" : "aggregate/packed";
        assert.equal(fast.paths.find((p) => p.path === path)?.rows, 400n, sql);
        laneCeiling.off = true;
        try {
          assert.deepEqual({ ...fast, paths: [] }, { ...observe(), paths: [] }, sql);
        } finally {
          laneCeiling.off = false;
        }
      }
      profiled.close();
      const s = paged.session();
      // Clean (Packed) leaves faulted from the file.
      checkAll(s);
      // A writer's uncommitted changes live in Decoded leaves: the atoms fall back to the evaluator.
      s.execute("BEGIN");
      s.execute("INSERT INTO vt VALUES (1000, 1, 'a', '\\x00'::bytea, '{a}', '{3}', 1)");
      s.execute("UPDATE vt SET s = 'é' WHERE id = 6");
      checkAll(s);
      s.execute("ROLLBACK");
    } finally {
      paged.close();
    }
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

test("packed text selections preserve metered bigint reductions and operator profiles", () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-text-reductions-"));
  try {
    const path = join(dir, "s.jed");
    const file = createDatabase(path, { skipFsync: true });
    const seed = file.session();
    seed.execute("CREATE TABLE t (id i32 PRIMARY KEY, s text, v i64)");
    // Repeated strings exercise dictionary entries whose first reference
    // may have been skipped by a short-circuit. Include a late wide value
    // that makes one window decline after a partial private sum.
    seed.execute(
      "INSERT INTO t SELECT g, CASE WHEN g%7=0 THEN NULL WHEN g%7=1 THEN '' " +
        "WHEN g%7=2 THEN '🦀é' ELSE '東京' || (g%5)::text END, " +
        "CASE WHEN g=997 THEN 9007199254740993 WHEN g%11=0 THEN NULL " +
        "ELSE g*987654321::i64 END FROM generate_series(1, 1200) g",
    );
    file.close();
    const db = openDatabase(path, { skipFsync: true });
    try {
      const s = db.session({ capturePlan: true, maxCost: 1000000n, lifetimeMaxCost: 10000000n });
      for (const filter of [
        "$1 <= s AND s < $2",
        "NOT (s >= $2 OR (s < $1 AND id < 980)) OR s IS NULL",
        "id < 900 AND (s LIKE $1 OR s NOT LIKE $2)",
        "s <> $2 AND (s = $1 OR s IS NOT NULL)",
      ]) {
        const stmt = s.prepareStatement(
          "SELECT count(*), count(s), sum(v), avg(v) FROM t WHERE " + filter,
        );
        for (const args of [
          [textValue("東京%"), textValue("🦀%")],
          [textValue(""), textValue("🦀é")],
          [textValue("東京0"), textValue("東京3")],
        ]) {
          const observe = () => {
            const r = s.queryPrepared(stmt, args);
            const rows = [...r];
            r.close();
            return { rows, cost: r.cost, profile: r.stats.plan.map((p) => [p.node, p.actualCost]) };
          };
          const batch = observe();
          laneCeiling.off = true;
          try {
            assert.deepEqual(batch, observe(), filter);
          } finally {
            laneCeiling.off = false;
          }
        }
      }
    } finally {
      db.close();
    }
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

const TEXT_ARRAY: ColType = { kind: "array", elem: { kind: "scalar", scalar: "text" } };

function textArrayBody(elems: (string | null)[]): Uint8Array {
  const elements: Value[] = elems.map((e) => (e === null ? { kind: "null" } : textValue(e)));
  const v: Value =
    elements.length === 0
      ? { kind: "array", dims: [], lbounds: [], elements }
      : { kind: "array", dims: [elements.length], lbounds: [1], elements };
  return encodeValue(TEXT_ARRAY, v).subarray(1);
}

test("utf8CodePoints counts well-formed UTF-8 and rejects the rest", () => {
  const enc = new TextEncoder();
  for (const s of ["", "a", "é", "ñandú", "😀豈", "﻿a"]) {
    const b = enc.encode(s);
    assert.equal(utf8CodePoints(b, 0, b.length), [...s].length, s);
  }
  for (const bad of [
    [0xff],
    [0xc0, 0x80],
    [0xed, 0xa0, 0x80],
    [0xf4, 0x90, 0x80, 0x80],
    [0xe2, 0x82],
  ]) {
    const b = Uint8Array.from(bad);
    assert.equal(utf8CodePoints(b, 0, b.length), -1, bad.join(","));
  }
});

test("arrayElementSpans walks well-formed bodies and rejects malformed ones", () => {
  const spans: number[] = [];
  const text = { width: 0, text: true };
  const body = textArrayBody(["a", null, "é", ""]);
  assert.equal(arrayElementSpans(body, 0, body.length, text, spans), 4);
  assert.equal(arrayElementSpans(body, 0, body.length, text), 4);
  const elems = [];
  for (let s = 0; s < spans.length; s += 2)
    elems.push([...body.subarray(spans[s]!, spans[s + 1]!)]);
  assert.deepEqual(elems, [
    [0, 1, 0x61],
    [0, 2, 0xc3, 0xa9],
    [0, 0],
  ]);
  const empty = textArrayBody([]);
  assert.equal(arrayElementSpans(empty, 0, empty.length, text, spans), 0);
  assert.equal(spans.length, 0);
  // Truncated, trailing bytes, a reserved flag bit, ndim over the maximum.
  const ab = textArrayBody(["ab", "c"]);
  const bounds = ab.slice();
  new DataView(bounds.buffer).setInt32(6, 0x7fffffff);
  assert.equal(arrayElementSpans(bounds, 0, bounds.length, text, spans), null);
  assert.equal(arrayElementSpans(bounds, 0, bounds.length, text), null);
  assert.equal(arrayElementSpans(ab, 0, ab.length - 1, text, spans), null);
  const trailing = Uint8Array.from([...ab, 0]);
  assert.equal(arrayElementSpans(trailing, 0, trailing.length, text, spans), null);
  const flags = Uint8Array.from(ab);
  flags[1] = 0x02;
  assert.equal(arrayElementSpans(flags, 0, flags.length, text, spans), null);
  const ndim = Uint8Array.from(ab);
  ndim[0] = 7;
  assert.equal(arrayElementSpans(ndim, 0, ndim.length, text, spans), null);
  // An element that is not valid UTF-8 leaves the decoder to report it; as bytea it is well-formed.
  const inv = Uint8Array.from(textArrayBody(["ab"]));
  inv[inv.length - 1] = 0xff;
  assert.equal(arrayElementSpans(inv, 0, inv.length, text, spans), null);
  assert.equal(arrayElementSpans(inv, 0, inv.length, { width: 0, text: false }, spans), 1);
});
