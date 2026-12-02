// A base-plus-offsets region with exceptions (region kind 6, src/leaf_pfor.ts; format.md "Leaf node").
// The size facts must equal the layout rule measured over the whole column, through adds and
// removals; and a workload whose leaves take the region must read back the rows it wrote, with every
// leaf's size from its page equal to the size measured from its rows, under each exception cap.
// Mirrors impl/go/leaf_forx_test.go.

import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import {
  ForPage,
  type ForRange,
  forRangeAdd,
  newForColRange,
  setLeafPatchCheck,
} from "../src/format.ts";
import { forWidth } from "../src/leaf_compact.ts";
import { PFOR_DEEP, PFOR_MAX_K, PforAcc, pforStats, setPforCap } from "../src/leaf_pfor.ts";
import { setLeafSizesCheck } from "../src/pmap.ts";
import type { Snapshot } from "../src/snapshot.ts";
import { createDatabase, openDatabase } from "../src/tooling.ts";
import { query } from "./util.ts";

// bruteSaving is kind 6's saving over a whole column (spec/fileformat/verify.rb offsets_plan): every
// width narrower than kind 1's and every base among the present values, n rows of width w.
function bruteSaving(vals: bigint[], n: number, w: number): number {
  if (vals.length === 0) return 0;
  const sorted = vals.slice().sort((a, b) => (a < b ? -1 : a > b ? 1 : 0));
  const k1bw = forWidth(w, sorted[sorted.length - 1]! - sorted[0]!);
  let best = -1;
  for (const bw of [0, 1, 2, 4]) {
    if (bw >= k1bw) break;
    const r = bw === 0 ? 0n : (1n << BigInt(8 * bw)) - 1n;
    for (let j = 0; j < sorted.length; j++) {
      if (j > 0 && sorted[j] === sorted[j - 1]) continue;
      const b = sorted[j]!;
      let above = 0;
      for (const v of sorted) if (v > b + r) above++;
      const e = j + above;
      if (e > PFOR_MAX_K) continue;
      const size = (e + 1) * (w + 2) + n * bw;
      if (best < 0 || size < best) best = size;
    }
  }
  if (best < 0) return 0;
  return Math.max(0, n * w - best);
}

// A deterministic xorshift32 stream.
function rng(seed: number): () => number {
  let x = seed >>> 0 || 1;
  return () => {
    x ^= x << 13;
    x >>>= 0;
    x ^= x >>> 17;
    x ^= x << 5;
    x >>>= 0;
    return x;
  };
}

test("kind 6 size facts equal the layout rule through adds and removals", () => {
  const next = rng(0x6a656462);
  for (let round = 0; round < 400; round++) {
    const w = [2, 4, 8][round % 3]!;
    const big = w > 4;
    const n = 1 + (next() % 120);
    // A cluster of close values and a few far ones, some repeated.
    const far = 1 + (next() % 40);
    const spread = [0, 200, 60000, 5_000_000][next() % 4]!;
    const span = w === 2 ? 30000 : w === 4 ? 2_000_000_000 : 4_000_000_000_000;
    const vals: bigint[] = [];
    for (let i = 0; i < n; i++) {
      let v: number;
      if (next() % 100 < far) v = (next() % 2 === 0 ? 1 : -1) * (next() % span);
      else v = spread === 0 ? 7 : 7 + (next() % spread);
      if (w === 2) v = Math.max(-32768, Math.min(32767, v));
      vals.push(BigInt(v));
    }
    const acc = new PforAcc(big);
    for (let i = 0; i < vals.length; i++) {
      acc.add(big ? vals[i]! : Number(vals[i]!));
      const got = acc.saving(i + 1, w);
      const want = bruteSaving(vals.slice(0, i + 1), i + 1, w);
      assert.equal(got, want, `round ${round} w ${w} after ${i + 1} adds`);
    }
    // Remove values one at a time while the facts stay exact; a stale removal ends the round.
    const left = vals.slice();
    while (left.length > 0) {
      const at = next() % left.length;
      const v = left[at]!;
      if (acc.remove(big ? v : Number(v))) break;
      left.splice(at, 1);
      assert.equal(
        acc.saving(n, w),
        bruteSaving(left, n, w),
        `round ${round} w ${w} after a removal`,
      );
    }
  }
});

// A removal the facts follow exactly must leave what a fresh measurement of the remaining values
// gives: the same layout at every row count and the same ends. Removals mostly take an end, as
// sequential deletes do, and the facts run at both depths. Mirrors impl/go/leaf_pfor_test.go.
test("kind 6 size facts follow removals at either end exactly, at both depths", () => {
  const next = rng(0x70666f72);
  let exact = 0;
  for (let round = 0; round < 400; round++) {
    const w = [2, 4, 8][round % 3]!;
    const big = w > 4;
    const deep = round % 2 === 0;
    const spread = [4, 300, 60000][next() % 3]!;
    const gen = (): number => (next() % 20 === 0 ? next() % 30000 : 100 + (next() % spread));
    const pv = (v: number): number | bigint => (big ? BigInt(v) : v);
    const build = (vs: number[], d: boolean): PforAcc => {
      const a = new PforAcc(big, d);
      for (const v of vs) a.add(pv(v));
      return a;
    };
    const vals: number[] = [];
    for (let i = next() % 200; i >= 0; i--) vals.push(gen());
    let acc = build(vals, deep);
    for (let step = 0; step < 300 && vals.length > 0; step++) {
      if (next() % 3 === 0) {
        const v = gen();
        vals.push(v);
        acc.add(pv(v));
      } else {
        const sorted = vals.slice().sort((a, b) => a - b);
        const pick = next() % 3;
        const v =
          pick === 0
            ? sorted[0]!
            : pick === 1
              ? sorted[sorted.length - 1]!
              : sorted[next() % sorted.length]!;
        vals.splice(vals.indexOf(v), 1);
        if (acc.remove(pv(v))) {
          acc = build(vals, true); // measured again, as refresh does
          continue;
        }
        exact++;
      }
      if (vals.length === 0) break;
      const want = build(vals, false);
      assert.equal(acc.min(), want.min(), `round ${round}: min`);
      assert.equal(acc.max(), want.max(), `round ${round}: max`);
      for (const n of [vals.length, vals.length + 7, 4 * vals.length]) {
        assert.deepEqual(
          acc.plan(n, w),
          want.plan(n, w),
          `round ${round} w ${w} n ${n} deep ${deep}`,
        );
      }
    }
  }
  assert.ok(exact >= 10000, `only ${exact} removals were followed exactly`);
});

// Removing ascending values from the low end, as a range delete does, needs a new measurement every
// time at depth 17 and about once per PFOR_DEEP − 17 removals at PFOR_DEEP.
test("deep kind 6 facts absorb removals at an end", () => {
  const count = (deep: boolean): number => {
    const fresh = (from: number): PforAcc => {
      const a = new PforAcc(false, deep);
      for (let v = from; v < 2000; v++) a.add(v);
      return a;
    };
    let acc = fresh(0);
    let stale = 0;
    for (let v = 0; v < 1000; v++) {
      if (acc.remove(v)) {
        stale++;
        acc = fresh(v + 1);
      }
    }
    return stale;
  };
  assert.equal(count(false), 1000);
  const deep = count(true);
  assert.ok(deep <= Math.floor(1000 / (PFOR_DEEP - PFOR_MAX_K - 1)) + 1, `${deep} at PFOR_DEEP`);
});

function pforWorkload(dir: string, cap: number): string {
  setPforCap(cap);
  setLeafSizesCheck(true);
  setLeafPatchCheck(true);
  const path = join(dir, `pfor-${cap}.jed`);
  let db = createDatabase({ path, pageSize: 4096, skipFsync: true });
  let sess = db.session();
  const out: string[] = [];
  try {
    const reopen = (): void => {
      sess.close();
      db.close();
      db = openDatabase(path, { skipFsync: true });
      sess = db.session();
    };
    const show = (sql: string): void => {
      for (const row of query(sess, sql)) out.push(row.join("|"));
    };
    sess.execute(
      "CREATE TABLE f (id bigint PRIMARY KEY, a integer, b bigint, c smallint, d date, e bigint)",
    );
    sess.execute(`INSERT INTO f SELECT x, x % 7, CASE WHEN x % 97 = 0 THEN 9000000000 + x ELSE x % 50 END,
      CASE WHEN x % 13 = 0 THEN NULL ELSE 3 END, DATE '2024-01-01' + (x % 3),
      CASE WHEN x % 29 = 0 THEN NULL ELSE x * 1000 + x % 3 END FROM generate_series(1, 3000) AS g(x)`);
    reopen();
    sess.execute("UPDATE f SET a = 2000000000 WHERE id = 10");
    sess.execute("UPDATE f SET c = -32000 WHERE id = 500");
    sess.execute("UPDATE f SET a = -2000000000 WHERE id IN (1200, 1201)");
    reopen();
    show("SELECT count(*), sum(a), sum(b), sum(c), min(d), max(d), sum(e) FROM f");
    sess.execute("UPDATE f SET a = 3 WHERE id = 10");
    sess.execute("DELETE FROM f WHERE id % 97 = 0 AND id < 1500");
    sess.execute(
      "INSERT INTO f VALUES (5000, 1, 7000000000000, NULL, DATE '1999-12-31', 123456789012)",
    );
    reopen();
    show("SELECT count(*), sum(a), sum(b), sum(c), min(d), max(d), sum(e) FROM f");
    sess.execute("UPDATE f SET e = -5 WHERE id % 300 = 7");
    sess.execute("DELETE FROM f WHERE id BETWEEN 2000 AND 2100");
    reopen();
    show("SELECT count(*), sum(e), min(e), max(e) FROM f");
    show(
      "SELECT id, a, b, c, d, e FROM f WHERE id IN (10, 97, 500, 1200, 1201, 1552, 1807, 5000) ORDER BY id",
    );
    show("SELECT * FROM f ORDER BY id");
    sess.close();
    db.close();
    // Every leaf's size from its page equals the size measured from its rows.
    const check = openDatabase(path, { skipFsync: true });
    try {
      const committed = (check as unknown as { core: { committed: Snapshot } }).core.committed;
      assert.ok(committed.store("f").checkPackedSizes() > 0, "no packed leaf was checked");
    } finally {
      check.close();
    }
    assert.ok(readFileSync(path).length > 0);
  } finally {
    setPforCap(PFOR_MAX_K);
    setLeafSizesCheck(false);
    setLeafPatchCheck(false);
  }
  return out.join("\n");
}

test("kind 6 regions read back their rows under each exception cap", () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-leaf-pfor-"));
  try {
    const plain = pforWorkload(dir, 0);
    for (const cap of [1, 4, PFOR_MAX_K]) {
      const before = pforStats.regions;
      assert.equal(pforWorkload(dir, cap), plain, `cap ${cap}: rows differ from kind 1 alone`);
      assert.ok(pforStats.regions > before, `cap ${cap}: the workload wrote no kind 6 region`);
    }
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// A lazy leaf's 8-byte column is measured from its page slots as (high, low) number pairs
// (format.ts ForPage), building bigints only for the page's own extremes. The
// range and the facts must equal adding every value as a bigint, with rows already decoded (added
// as bigints) mixed in, over NULLs, duplicates, the extremes and negative values.
test("8-byte page slots measure as their bigints", () => {
  let seed = 0x9e3779b9;
  const rnd = (k: number): number => {
    seed = (Math.imul(seed, 1103515245) + 12345) >>> 0;
    return Math.floor(((seed >>> 8) / 0x100_0000) * k);
  };
  const MIN = -(1n << 63n);
  const MAX = (1n << 63n) - 1n;
  const bias = 1n << 63n;
  const pick = (base: bigint, spread: number): bigint => {
    switch (rnd(40)) {
      case 0:
        return MIN;
      case 1:
        return MAX;
      case 2:
        return BigInt(rnd(1 << 30)) * BigInt(rnd(1 << 30)) * (rnd(2) === 0 ? 1n : -1n);
      case 3:
        return -1n - BigInt(rnd(1000));
      default: {
        const v = base + BigInt(rnd(spread)) - BigInt(spread >> 1);
        return v < MIN ? MIN : v > MAX ? MAX : v;
      }
    }
  };
  const same = (a: ForRange, b: ForRange, n: number, what: string): void => {
    assert.equal(a.any, b.any, what);
    assert.equal(a.lo, b.lo, what);
    assert.equal(a.hi, b.hi, what);
    const x = a.pf!;
    const y = b.pf!;
    assert.deepEqual(x.lo, y.lo, what);
    assert.deepEqual(x.hi, y.hi, what);
    assert.equal(x.np, y.np, what);
    assert.equal(x.full, y.full, what);
    assert.equal(x.skipLo, y.skipLo, what);
    assert.equal(x.skipHi, y.skipHi, what);
    assert.equal(x.saving(n, 8), y.saving(n, 8), what);
    assert.deepEqual(x.plan(n, 8), y.plan(n, 8), what);
  };
  const bases = [
    0n,
    -5n,
    1n << 40n,
    -(1n << 52n),
    (1n << 53n) + 3n,
    MIN + 10n,
    MAX - 10n,
    -(1n << 62n),
  ];
  const spreads = [1, 3, 200, 70000, 1 << 30, 2 ** 52];
  for (let trial = 0; trial < 600; trial++) {
    const base = bases[rnd(bases.length)]!;
    const spread = spreads[rnd(spreads.length)]!;
    const n = [1, 5, 17, 34, 35, 36, 70, 128, 129, 200, 2000][rnd(11)]!;
    const deep = rnd(4) === 0;
    const nullPct = rnd(3) === 0 ? 30 : 2;
    const decodedPct = rnd(3) === 0 ? 20 : 0;
    const dupPct = rnd(2) === 0 ? 40 : 0;
    // The rows in random order, ascending (a column that rises with the key) or descending.
    const order = rnd(3);
    const vals: (bigint | null)[] = [];
    let prev: bigint | null = null;
    for (let i = 0; i < n; i++) {
      if (rnd(100) < nullPct) {
        vals.push(null);
        continue;
      }
      const v: bigint = prev !== null && rnd(100) < dupPct ? prev : pick(base, spread);
      prev = v;
      vals.push(v);
    }
    if (order !== 0) {
      const present = vals
        .filter((v): v is bigint => v !== null)
        .sort((a, b) => (a < b ? -1 : a > b ? 1 : 0));
      if (order === 2) present.reverse();
      let k = 0;
      for (let i = 0; i < n; i++) if (vals[i] !== null) vals[i] = present[k++]!;
    }
    const old = newForColRange(8, deep);
    const neu = newForColRange(8, deep);
    const pg = new ForPage(8, old.pf!.depth);
    for (const v of vals) {
      if (v === null) continue;
      forRangeAdd(old, v);
      if (rnd(100) < decodedPct) {
        forRangeAdd(neu, v);
        continue;
      }
      const u = v + bias;
      pg.add(Number(u >> 32n), Number(u & 0xffff_ffffn));
    }
    pg.flush(neu);
    same(neu, old, n, `trial ${trial}`);
  }
});
