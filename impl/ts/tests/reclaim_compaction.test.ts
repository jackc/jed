// Reclamation in a never-reopened store (an in-memory database or attachment, a session temp domain):
// each commit lists the pages it orphans on the store's in-memory free list, and the next commit
// reuses them (spec/design/incremental-reclaim.md §10). These per-core tests cover what the corpus
// cannot: the accounting invariant after every commit (every body page below the high-water is live or
// listed), that no reachability walk runs, and the watermark gate (a pinned reader holds back the
// generations listed after its version, and only those).

import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { capFirstBody } from "../src/cap.ts";
import type { Engine } from "../src/executor.ts";
import { reachablePages, reclaimWalks } from "../src/format.ts";
import {
  attachMemory,
  createDatabase,
  Database,
  incrVerify,
  queryOutcome,
  type Session,
  type Value,
} from "../src/tooling.ts";
import { memDb } from "./mem_db.ts";

// Every commit in this file also checks its free list against a reachability walk (persist.ts
// incrCheckMemory).
incrVerify.enabled = true;

const PAGE = 256;

// storageOf is the storage Engine of db's main database or of attachment name — a white-box reach
// into the private core (the analogue of the Go test's db.core.storage field).
function storageOf(db: Database, name = "main"): Engine {
  return (db as unknown as { core: { storageFor(name: string): Engine } }).core.storageFor(name);
}

// tempStorageOf is the storage Engine of sess's session-local temp domain.
function tempStorageOf(sess: Session): Engine {
  const temp = (sess as unknown as { engine: { tempStorage: Engine | null } }).engine.tempStorage;
  if (temp === null) throw new Error("the session has no temp domain");
  return temp;
}

// memoryUnlisted is the dead pages of an in-memory store that its free list does not name: zero after
// every commit of a store created empty.
function memoryUnlisted(st: Engine): number {
  return st.pageCount - capFirstBody(st.paging!.cap()) - st.live.live - st.freePages.length;
}

function rowsOf(sess: Session, sql: string): Value[][] {
  const o = queryOutcome(sess, sql);
  if (o.kind !== "query") throw new Error("expected a query");
  return o.rows;
}

function textAt(rows: Value[][], i: number): string {
  const v = rows[i]![0]!;
  if (v.kind !== "text") throw new Error("expected a text value");
  return v.text;
}

// fill builds a small multi-level tree in table (a qualified or temp name).
function fill(sess: Session, create: string, table: string): void {
  sess.execute(`${create} ${table} (id i32 PRIMARY KEY, pad text)`);
  const base = "x".repeat(40);
  for (let i = 1; i <= 30; i++) {
    sess.execute(`INSERT INTO ${table} VALUES (${i}, 'r${String(i).padStart(2, "0")}-${base}')`);
  }
}

// churnSetup builds a small multi-level tree in an in-memory database at page 256.
function churnSetup(): { db: Database; sess: Session } {
  const db = memDb(PAGE);
  const sess = db.session();
  fill(sess, "CREATE TABLE", "t");
  return { db, sess };
}

// churnSql is the single-row UPDATE of round k: an autocommit copy-on-write commit that orphans its
// root→leaf path and the catalog pages it changed.
function churnSql(k: number, table = "t"): string {
  return `UPDATE ${table} SET pad = 'a${k}-${"y".repeat(40)}' WHERE id = 15`;
}

test("in-memory churn stays at its live pages plus one commit's path", () => {
  const rounds = 300;
  const { db, sess } = churnSetup();
  const st = storageOf(db);
  const walks = reclaimWalks.count;
  let written = 0;
  for (let k = 0; k < rounds; k++) {
    const before = st.pageCount;
    sess.execute(churnSql(k));
    assert.equal(
      memoryUnlisted(st),
      0,
      `round ${k}: ${st.pageCount} pages, ${st.live.live} live, ${st.freePages.length} free`,
    );
    assert.equal(
      st.incr!.gens.length,
      1,
      `round ${k}: with no reader pinned, the only generation is the commit's own`,
    );
    // An update in place orphans what it writes.
    if (k === 0) written = st.incr!.gens[0]!.pages.length;
    else assert.equal(st.pageCount, before, `round ${k}: the high-water moved under steady churn`);
  }
  assert.equal(reclaimWalks.count - walks, 0, `commits walked the database (want 0 of ${rounds})`);

  // The store holds its live pages plus one commit's path, not twice its live pages, and the
  // storage gauge reports exactly that high-water.
  const first = capFirstBody(st.paging!.cap());
  const want = first + st.live.live + written;
  assert.ok(
    st.pageCount <= want,
    `high-water ${st.pageCount} after churn, want at most ${want} (${st.live.live} live + ${written} written by one commit)`,
  );
  assert.ok(written < st.live.live, `one commit wrote ${written} of ${st.live.live} live pages`);
  assert.equal(db.storageBytes("main"), BigInt(st.pageCount * PAGE));
  assert.ok(db.storageBytes("main") <= BigInt(want * PAGE));
  const committed = (db as unknown as { core: { committed: Engine["committed"] } }).core.committed;
  assert.equal(reachablePages(committed, st.paging!, 0).size, st.live.live);

  // The churned value and every row survive the reuse (a reused page was dead, never a live one).
  const got = rowsOf(sess, "SELECT pad FROM t WHERE id = 15");
  assert.equal(got.length, 1);
  assert.equal(textAt(got, 0), `a${rounds - 1}-${"y".repeat(40)}`);
  assert.equal(rowsOf(sess, "SELECT id FROM t").length, 30);
  db.close();
});

test("a pinned reader holds back only the generations listed after its version", () => {
  const { db, sess } = churnSetup();
  const st = storageOf(db);

  // A delete lists a large generation; the reader then pins the delete's version.
  sess.execute("DELETE FROM t WHERE id > 20");
  const listed = st.incr!.gens[0]!.pages.length;
  assert.ok(listed >= 4, `the delete listed only ${listed} pages`);
  const reader = db.readSession();
  const settled = st.pageCount;

  // That generation is not after the reader's version: commits reuse it with the reader open, so the
  // high-water holds until it is used up, while each commit's own orphans wait.
  sess.execute(churnSql(0));
  assert.equal(st.pageCount, settled, "the delete's pages were reusable under the reader");
  assert.equal(st.incr!.gens.length, 1, "one commit under the reader leaves one generation");
  for (let k = 1; k < 100; k++) {
    sess.execute(churnSql(k));
    assert.equal(memoryUnlisted(st), 0, `round ${k} under the reader left dead pages unlisted`);
  }
  assert.equal(st.incr!.gens.length, 100, "every commit under the reader keeps its generation");
  const withReader = st.pageCount;
  assert.ok(
    withReader >= settled + 100,
    `100 commits under the reader raised the high-water only from ${settled} to ${withReader}; their orphans must wait`,
  );
  assert.equal(db.storageBytes("main"), BigInt(withReader * PAGE));
  assert.equal(rowsOf(reader, "SELECT id FROM t").length, 20, "the reader still sees its version");

  // Closing the reader merges every generation: further churn reuses them and never extends.
  reader.close();
  for (let k = 100; k < 200; k++) {
    sess.execute(churnSql(k));
    assert.equal(st.incr!.gens.length, 1, `round ${k} after the reader closed`);
  }
  assert.equal(st.pageCount, withReader, "after the reader closed the high-water moved");
  assert.equal(memoryUnlisted(st), 0);
  db.close();
});

// A session temp domain follows the same rule, gated on the session's own streaming cursors.
test("temp domain churn stays at its live pages", () => {
  const db = memDb(PAGE);
  const sess = db.session();
  fill(sess, "CREATE TEMP TABLE", "t");
  const st = tempStorageOf(sess);
  assert.deepEqual(st.initial, [], "the first temp commit listed the empty image's pages");
  sess.execute(churnSql(0));
  const settled = st.pageCount;
  for (let k = 1; k < 300; k++) {
    sess.execute(churnSql(k));
    assert.equal(
      memoryUnlisted(st),
      0,
      `round ${k}: ${st.pageCount} pages, ${st.live.live} live, ${st.freePages.length} free`,
    );
  }
  assert.equal(st.pageCount, settled, "the temp high-water moved under steady churn");
  assert.equal(rowsOf(sess, "SELECT id FROM t").length, 30);
  sess.close();
  db.close();
});

// An in-memory attachment merges all of its generations or none: it knows only whether a reader pins
// a version older than the committed one.
test("in-memory attachment churn stays at its live pages and waits for every reader", () => {
  const db = memDb(PAGE);
  db.attach("aux", attachMemory(), false);
  const sess = db.session();
  fill(sess, "CREATE TABLE", "aux.t");
  const st = storageOf(db, "aux");
  assert.deepEqual(st.initial, [], "the first commit listed the empty image's pages");
  sess.execute(churnSql(0, "aux.t"));
  const settled = st.pageCount;
  for (let k = 1; k < 100; k++) {
    sess.execute(churnSql(k, "aux.t"));
    assert.equal(memoryUnlisted(st), 0, `round ${k} left dead pages unlisted`);
  }
  assert.equal(st.pageCount, settled, "the attachment's high-water moved under steady churn");
  assert.equal(db.storageBytes("aux"), BigInt(settled * PAGE));

  // A reader pins the handle's version, which attachment-only commits do not advance: it may hold
  // any older root of the attachment, so every generation waits for it (transactions.md §8).
  const reader = db.readSession();
  const pinned = textAt(rowsOf(reader, "SELECT pad FROM aux.t WHERE id = 15"), 0);
  for (let k = 100; k < 150; k++) {
    sess.execute(churnSql(k, "aux.t"));
    assert.equal(memoryUnlisted(st), 0, `round ${k} under the reader left dead pages unlisted`);
    assert.equal(
      textAt(rowsOf(reader, "SELECT pad FROM aux.t WHERE id = 15"), 0),
      pinned,
      `round ${k}: the reader's snapshot of the attachment changed`,
    );
  }
  const grown = st.pageCount;
  assert.ok(
    grown >= settled + 40,
    `commits under a reader raised the high-water only from ${settled} to ${grown}`,
  );
  assert.equal(textAt(rowsOf(reader, "SELECT pad FROM aux.t WHERE id = 15"), 0), pinned);

  // Closing the reader merges every generation: further churn reuses them and never extends.
  reader.close();
  for (let k = 150; k < 250; k++) sess.execute(churnSql(k, "aux.t"));
  assert.equal(st.pageCount, grown, "after the reader closed the high-water moved");
  assert.equal(memoryUnlisted(st), 0);
  sess.close();
  db.close();
});

// A store loaded from an image starts as a file opened from those bytes (incremental-reclaim.md
// §10.4): its first commit also lists the image's free-list chain pages, and from then on the
// invariant holds.
test("a store loaded from raw file bytes lists the image's free-list chain", () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-reclaim-image-"));
  let bytes: Uint8Array;
  try {
    const path = join(dir, "image.jed");
    const file = createDatabase(path, { pageSize: PAGE, skipFsync: true });
    file.execute("CREATE TABLE t (id i32 PRIMARY KEY, pad text)");
    file.execute("INSERT INTO t SELECT g, lpad(g::text, 60, 'x') FROM generate_series(1, 500) g");
    file.execute("DELETE FROM t WHERE id % 3 = 0");
    file.execute("UPDATE t SET pad = 'z' WHERE id = 10");
    file.close();
    bytes = readFileSync(path);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
  const db = Database.deserialize(bytes);
  const st = storageOf(db);
  const chain = st.freeChain.slice();
  assert.ok(chain.length > 0, "the image persisted its free list in chain pages");
  assert.equal(memoryUnlisted(st), chain.length + st.incr!.tolerated);
  const tolerated = st.incr!.tolerated;
  const walks = reclaimWalks.count;

  const sess = db.session();
  sess.execute("UPDATE t SET pad = 'm0' WHERE id = 20");
  for (const page of chain) {
    assert.ok(st.freePages.includes(page), `chain page ${page} of the image is not listed`);
  }
  assert.deepEqual(st.freeChain, []);
  assert.equal(memoryUnlisted(st), tolerated);
  for (let k = 1; k < 20; k++) {
    sess.execute(`UPDATE t SET pad = 'm${k}' WHERE id = 20`);
    assert.equal(memoryUnlisted(st), tolerated, `round ${k}`);
  }
  assert.equal(reclaimWalks.count - walks, 0, "an image without leaks never rebuilds");
  assert.equal(rowsOf(sess, "SELECT id FROM t").length, 334);
  sess.close();
  db.close();
});

// The leak backstop (incremental-reclaim.md §3.5, §10.4): a store whose image carried dead pages no
// list names rebuilds its free list once, when no reader pins an older version. The leak is modelled
// here by dropping the free list of a store, as raw file bytes written under the old rule carry it.
test("a store that began with leaked pages rebuilds its free list once", () => {
  const { db, sess } = churnSetup();
  const st = storageOf(db);
  sess.execute("INSERT INTO t SELECT g, lpad(g::text, 60, 'x') FROM generate_series(100, 400) g");
  sess.execute("DELETE FROM t WHERE id >= 100");
  sess.execute(churnSql(0));
  const dropped = st.freePages.length;
  assert.ok(
    dropped > 16 && dropped * 16 > st.live.live,
    `${dropped} free pages, ${st.live.live} live`,
  );
  st.freePages = [];
  st.incr!.gens = [];
  st.incr!.tolerated = dropped;
  const walks = reclaimWalks.count;

  // A reader pinned before the next commit defers the rebuild: the leak stays, exactly counted.
  const reader = db.readSession();
  sess.execute(churnSql(1));
  assert.equal(reclaimWalks.count - walks, 0, "the rebuild ran under an older reader");
  assert.equal(memoryUnlisted(st), dropped);
  reader.close();

  sess.execute(churnSql(2));
  assert.equal(reclaimWalks.count - walks, 1, "the leak trigger did not rebuild");
  assert.equal(memoryUnlisted(st), 0);
  assert.equal(st.incr!.tolerated, 0);
  assert.deepEqual(st.incr!.gens, []);
  for (let k = 3; k < 20; k++) sess.execute(churnSql(k));
  assert.equal(reclaimWalks.count - walks, 1, "a later commit rebuilt again");
  assert.equal(memoryUnlisted(st), 0);
  assert.equal(rowsOf(sess, "SELECT id FROM t").length, 30);
  sess.close();
  db.close();
});

// A store loaded from a corrupt image can orphan a page twice, or orphan a page its free list holds.
// The commit fails closed (XX001) before it writes anything, the store's accounting is unchanged,
// and the next commit succeeds. A healthy store cannot reach this, so the test plants the page
// through the empty-image list, which joins every commit's orphan set.
test("an in-memory commit fails closed on a twice-orphaned page", () => {
  const { db, sess } = churnSetup();
  const st = storageOf(db);
  for (let k = 0; k < 20; k++) sess.execute(churnSql(k));
  const before = [st.pageCount, st.live.live, st.freePages.length];
  const expectCorrupt = (what: string, message: string): void => {
    assert.throws(
      () => sess.execute(churnSql(100)),
      (e: unknown) => {
        const err = e as { state?: string; message?: string };
        return err.state === "data_corrupted" && err.message === `XX001: ${message}`;
      },
      what,
    );
    assert.deepEqual([st.pageCount, st.live.live, st.freePages.length], before, what);
  };

  // The catalog root is rewritten, and so orphaned, by every commit.
  st.initial = [st.storageBudget.lastCatRoot];
  expectCorrupt("a page orphaned twice", "a page is referenced twice");
  st.initial = [st.freePages[st.freePages.length - 1]!];
  expectCorrupt("an orphan on the free list", "a referenced page is on the free list");

  st.initial = [];
  sess.execute(churnSql(102));
  assert.equal(memoryUnlisted(st), 0);
  sess.close();
  db.close();
});
