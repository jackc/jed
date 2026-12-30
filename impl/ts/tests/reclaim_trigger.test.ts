// The reclamation triggers. A file commit lists the pages it orphans in its own free list
// (incremental-reclaim.md), so steady churn never walks the database and the file stays at its live
// pages plus what the last commit wrote. An in-memory store follows the same rule
// (reclaim_compaction.test.ts). This test runs a steady single-row UPDATE churn on a file.

import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { capFirstBody } from "../src/cap.ts";
import { reclaimWalks } from "../src/format.ts";
import { close, create, execute } from "../src/tooling.ts";

const ROUNDS = 200;
const SETUP =
  "INSERT INTO t SELECT g, 'pad-pad-pad-pad-pad-pad-pad-pad' || g::text FROM generate_series(1, 1000) g";
const churn = (k: number): string => `UPDATE t SET pad = 'r${k}' WHERE id = 500`;

test("file commits list their orphans", () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-trigger-"));
  try {
    const db = create(join(dir, "trigger.jed"), { pageSize: 256 });
    execute(db, "CREATE TABLE t (id i32 PRIMARY KEY, pad text)");
    execute(db, SETUP);
    const walks = reclaimWalks.count;
    for (let k = 0; k < 2 * ROUNDS; k++) {
      execute(db, churn(k));
      // Every page below the high-water is meta, live, listed free, or a free-list chain or manifest
      // page the commit itself wrote.
      const first = capFirstBody(db.paging!.cap());
      const unlisted =
        db.pageCount - first - db.live.live - db.freePages.length - db.freeChain.length;
      assert.ok(
        unlisted >= 0 && unlisted <= 2,
        `round ${k}: ${db.pageCount} pages, ${db.live.live} live, ${db.freePages.length} free, ` +
          `${db.freeChain.length} chain: ${unlisted} dead pages unlisted`,
      );
    }
    assert.equal(
      reclaimWalks.count - walks,
      0,
      `steady commits walked the database (want 0 of ${2 * ROUNDS})`,
    );
    close(db);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
