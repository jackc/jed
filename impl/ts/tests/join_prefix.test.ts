import assert from "node:assert/strict";
import test from "node:test";
import { createMemoryDatabase } from "../src/lib.ts";
import { Input } from "../src/resident.ts";
import { intValue } from "../src/value.ts";

test("join prefixes retire byte keys after their last probe", () => {
  const db = createMemoryDatabase();
  const append = Input.prototype.appendBody;
  try {
    const s = db.session({
      maxCost: 500_000n,
      lifetimeMaxCost: 3_000_000n,
      maxQueryMemoryBytes: 4_194_304n,
      capturePaths: true,
    });
    s.execute("CREATE TABLE t (k text, ref text)");
    s.execute("INSERT INTO t VALUES ('one','two'), ('two','one'), ('more',NULL)");
    // Scans own two columns each. In a six-slot prefix only b.ref
    // survives the first LEFT join. The final count needs no bodies.
    const copied: number[] = [];
    Input.prototype.appendBody = function (c, body) {
      if (this.cols.length === 6) copied.push(c);
      append.call(this, c, body);
    };
    const rows = s.query(
      "SELECT COUNT(*) FROM t a LEFT JOIN t b ON a.k=b.k LEFT JOIN t c ON b.ref=c.k",
      [],
    );
    assert.deepEqual([...rows], [[intValue(3n)]]);
    assert.equal(rows.stats.paths.find((p) => p.path === "join/typed")?.calls, 2n);
    assert.deepEqual(copied, [3, 3]);
    rows.close();
  } finally {
    Input.prototype.appendBody = append;
    db.close();
  }
});
