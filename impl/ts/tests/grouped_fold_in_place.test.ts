// Folding the bounded-spill aggregate's resident group state map in place (spec/design/memory.md
// §6.6.2) must be indistinguishable from decoding and re-encoding each state: the same rows, cost,
// error, and query-memory peak at every workMem (so the map spills at the same row) and under budgets
// around each statement's peak (so the same reservation is rejected). An internal invariant the corpus
// cannot isolate, since it never sees which form ran.

import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { setLoadAndPutForTest } from "../src/blocking.ts";
import { EngineError, createDatabase, queryMemoryPeak, queryOutcome } from "../src/tooling.ts";

const QUERIES = [
  "SELECT g, h, count(*), count(v), sum(v), sum(d), avg(d), min(h), max(d), bool_and(b), bit_or(v) FROM t GROUP BY g, h ORDER BY 1, 2",
  "SELECT g % 7, string_agg(h, ',' ORDER BY id), json_agg(v), count(DISTINCT v), sum(v) FILTER (WHERE b), array_agg(id ORDER BY id DESC) FROM t GROUP BY g % 7 ORDER BY 1",
  "SELECT g, h, sum(d), max(h) FROM t GROUP BY ROLLUP (g, h) ORDER BY 1, 2",
  "SELECT g, var_samp(d), stddev_pop(v::float8), corr(v, g), sum(v::float8), regr_count(v, g) FROM t GROUP BY g ORDER BY g",
  "SELECT count(*), sum(d), min(h), max(v) FROM t",
  "SELECT h, count(*) FROM t WHERE v > 0 GROUP BY h HAVING sum(d) > 0 ORDER BY h",
];

test("grouped fold in place matches load and put", () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-grouped-fold-in-place-"));
  const db = createDatabase({ path: join(dir, "in_place.jed"), skipFsync: true });
  const s = db.session();
  try {
    s.execute("CREATE TABLE t (id i32 PRIMARY KEY, g i32, h text, d decimal, v i32, b bool)");
    let seed = 7;
    const next = (n: number): number => {
      seed = (seed * 1103515245 + 12345) % 2147483648;
      return seed % n;
    };
    const values: string[] = [];
    for (let id = 1; id <= 300; id++) {
      const h =
        next(9) === 0 ? "NULL" : `'${String.fromCharCode(97 + next(5)).repeat(1 + next(40))}'`;
      // Decimals of growing magnitude and scale, so a sum's digit groups change as it folds.
      const scale = next(6);
      const whole = next(1 + id * id * 10);
      const d = scale === 0 ? `${whole}` : `${whole}.${String(next(1000)).padStart(scale, "0")}`;
      values.push(`(${id}, ${next(25)}, ${h}, ${d}, ${next(200) - 50}, ${next(3) !== 0})`);
    }
    s.execute(`INSERT INTO t VALUES ${values.join(", ")}`);
    const run = (sql: string, workMem: number, budget: bigint, loadAndPut: boolean) => {
      setLoadAndPutForTest(loadAndPut);
      s.setWorkMem(workMem);
      s.setMaxQueryMemoryBytes(budget);
      queryMemoryPeak.value = 0;
      try {
        const out = queryOutcome(s, sql);
        const rows =
          out.kind === "query"
            ? JSON.stringify(out.rows, (_, v) => (typeof v === "bigint" ? `${v}n` : v))
            : "";
        return { rows, cost: out.cost, error: "", peak: queryMemoryPeak.value };
      } catch (error) {
        if (!(error instanceof EngineError)) throw error;
        return { rows: "", cost: 0n, error: error.code(), peak: queryMemoryPeak.value };
      } finally {
        setLoadAndPutForTest(false);
      }
    };
    for (const sql of QUERIES) {
      const plain = run(sql, 1 << 30, 0n, false);
      assert.equal(plain.error, "", sql);
      for (const workMem of [256, 4096, 1 << 30]) {
        // The unlimited account, a huge active one, then budgets around the statement's peak.
        const peak = BigInt(run(sql, workMem, 1n << 40n, false).peak);
        const budgets = [0n, 1n << 40n];
        for (const b of [peak, peak - 1n, (peak * 3n) / 4n, peak / 2n]) if (b > 0n) budgets.push(b);
        for (const budget of budgets)
          assert.deepEqual(
            run(sql, workMem, budget, false),
            run(sql, workMem, budget, true),
            `${sql}: workMem ${workMem}, budget ${budget}`,
          );
      }
    }
  } finally {
    s.close();
    db.close();
    rmSync(dir, { recursive: true, force: true });
  }
});
