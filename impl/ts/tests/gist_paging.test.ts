// SQL cannot observe physical page reads. Count them at the block-store seam
// over an image with no manifest, so recovery doesn't contribute any reads.
import assert from "node:assert/strict";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { attachFile, createMemoryDatabase } from "../src/lib.ts";
import { errCode } from "./util.ts";
import { Meter } from "../src/cost.ts";
import { runSync } from "../src/execution.ts";
import { loadEngine, loadEnginePaged, toImage, verifyLivePages } from "../src/format.ts";
import { PAGE_GIST_INTERIOR, PAGE_GIST_LEAF, walkDiskGistSteps } from "../src/gist.ts";
import { MemoryBlockStore } from "../src/memoryblockstore.ts";
import { Pager } from "../src/pager.ts";
import { SharedPaging } from "../src/paging.ts";
import { persistImpl } from "../src/persist.ts";
import { Engine, execute } from "../src/tooling.ts";

const PAGE = 512;

class CountingStore extends MemoryBlockStore {
  readonly gistPages = new Set<number>();
  reads = 0;
  writes = 0;

  constructor(image: Uint8Array) {
    super(image);
    for (let off = 2 * PAGE; off < image.length; off += PAGE) {
      if (image[off] === PAGE_GIST_INTERIOR || image[off] === PAGE_GIST_LEAF)
        this.gistPages.add(off / PAGE);
    }
  }

  override writeAt(off: number, bytes: Uint8Array): void {
    // The superclass loads its initial image in one write.
    if (bytes.length === PAGE && (bytes[0] === PAGE_GIST_INTERIOR || bytes[0] === PAGE_GIST_LEAF))
      this.writes++;
    super.writeAt(off, bytes);
  }

  override readAt(off: number, length: number): Uint8Array {
    if (length === PAGE && this.gistPages.has(off / PAGE)) this.reads++;
    return super.readAt(off, length);
  }
}

function seed(): Uint8Array {
  const engine = new Engine();
  engine.pageSize = PAGE;
  execute(engine, "CREATE TABLE t (id i32 PRIMARY KEY, room i32)");
  execute(engine, "INSERT INTO t SELECT i, i FROM generate_series(1, 3000) i");
  execute(engine, "CREATE INDEX rooms ON t USING gist(room)");
  return toImage(engine.committed, PAGE, engine.committed.txid);
}

test("open reads no GiST pages and a selective probe prunes branches", () => {
  const store = new CountingStore(seed());
  const engine = loadEnginePaged(new SharedPaging(Pager.fromStore(store), PAGE));
  assert.ok(store.gistPages.size > 100);
  assert.equal(store.reads, 0);
  const out = execute(engine, "SELECT id FROM t WHERE room = 255");
  assert.equal(out.kind, "query");
  assert.deepEqual(out.rows, [[{ kind: "int", int: 255n }]]);
  assert.ok(store.reads > 0 && store.reads < store.gistPages.size / 2);
});

function publishedPages(engine: Engine): Set<number> {
  const pages = new Set<number>();
  const tree = engine.committed.indexStore("rooms").diskGist!;
  runSync(walkDiskGistSteps(tree, {}, pages));
  for (const page of pages) assert.ok(!engine.freePages.includes(page));
  return pages;
}

test("unrelated commits retain GiST roots without reading or writing nodes", () => {
  const store = new CountingStore(seed());
  const engine = loadEnginePaged(new SharedPaging(Pager.fromStore(store), PAGE));
  engine.persistHook = persistImpl;
  const root = engine.committed.gistRoots.get("rooms");
  assert.ok(root);
  execute(engine, "CREATE TABLE other (id i32 PRIMARY KEY)");
  execute(engine, "INSERT INTO other VALUES (1)");
  assert.deepEqual(engine.committed.gistRoots.get("rooms"), root);
  assert.equal(store.reads, 0);
  assert.equal(store.writes, 0);
  assert.deepEqual(publishedPages(engine), store.gistPages);
});

test("a selective edit faults just the touched paths and reverting it reuses the root", () => {
  const store = new CountingStore(seed());
  const engine = loadEnginePaged(new SharedPaging(Pager.fromStore(store), PAGE));
  engine.persistHook = persistImpl;
  const root = engine.committed.gistRoots.get("rooms");
  assert.ok(root);
  const verify = verifyLivePages.enabled;
  verifyLivePages.enabled = false;
  try {
    execute(engine, "BEGIN");
    execute(engine, "UPDATE t SET room = 301 WHERE id = 300");
    assert.ok(store.reads > 0 && store.reads < store.gistPages.size / 4);
    execute(engine, "UPDATE t SET room = 300 WHERE id = 300");
    execute(engine, "COMMIT");
    assert.ok(store.reads < store.gistPages.size / 2);
    assert.equal(store.writes, 0);
    assert.deepEqual(engine.committed.gistRoots.get("rooms"), root);
  } finally {
    verifyLivePages.enabled = verify;
  }
});

test("a GiST built before attachment publishes edits to later statements before commit", () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-gist-"));
  const db = createMemoryDatabase();
  try {
    const path = join(dir, "rooms.jed");
    const engine = new Engine();
    engine.pageSize = PAGE;
    execute(
      engine,
      "CREATE TABLE t (id i32 PRIMARY KEY, room i32, EXCLUDE USING gist (room WITH =))",
    );
    execute(engine, "INSERT INTO t SELECT i, i FROM generate_series(1, 30) i");
    writeFileSync(path, toImage(engine.committed, PAGE, engine.committed.txid));
    db.attach("aux", attachFile(path, { locking: "exclusive" }), false);
    const session = db.session();
    try {
      session.execute("BEGIN");
      session.execute("UPDATE aux.t SET room = 31 WHERE id = 30");
      assert.equal(
        errCode(() => session.execute("INSERT INTO aux.t VALUES (32, 31)")),
        "23P01",
      );
      session.execute("ROLLBACK");
    } finally {
      session.close();
    }
  } finally {
    db.close();
    rmSync(dir, { recursive: true, force: true });
  }
});

test("an edited GiST shares identical subtrees and retires only replaced pages", () => {
  const store = new CountingStore(seed());
  const engine = loadEnginePaged(new SharedPaging(Pager.fromStore(store), PAGE));
  engine.persistHook = persistImpl;
  const verify = verifyLivePages.enabled;
  verifyLivePages.enabled = true;
  try {
    execute(engine, "UPDATE t SET room = 301 WHERE id = 300");
    const edited = publishedPages(engine);
    const replaced = [...store.gistPages].filter((pg) => !edited.has(pg));
    assert.ok(replaced.length > 0 && replaced.length < store.gistPages.size / 2);
    assert.equal(store.writes, replaced.length);
    for (const page of replaced) assert.ok(engine.freePages.includes(page));

    // A forced free-list rebuild must follow all retained descendants.
    engine.liveAtCompaction = 0;
    execute(engine, "CREATE TABLE other (id i32 PRIMARY KEY)");
    assert.deepEqual(publishedPages(engine), edited);

    execute(engine, "REINDEX INDEX rooms");
    const rebuilt = publishedPages(engine);
    assert.equal(rebuilt.size, edited.size);
    for (const page of rebuilt) assert.ok(!edited.has(page));

    execute(engine, "DELETE FROM t");
    const empty = engine.committed.indexStore("rooms");
    assert.equal(empty.diskGist, null);
    assert.ok(!engine.committed.gistRoots.has("rooms"));
    execute(engine, "INSERT INTO t VALUES (1, 1)");
    assert.equal(publishedPages(engine).size, 1);
  } finally {
    verifyLivePages.enabled = verify;
  }
});

test("staging uses the private path edits before the next statement tree is published", () => {
  const snap = loadEngine(seed()).committed.clone();
  const store = snap.indexStore("rooms");
  const disk = store.diskGist!;
  const keys: Uint8Array[] = [];
  runSync(walkDiskGistSteps(disk, { leaf: (key) => keys.push(key) }));
  const meter = new Meter();
  assert.ok(runSync(store.removeIndexEntrySteps(keys[0]!, meter)));
  snap.refreshGistTrees();
  const tree = snap.gistTreeFor("rooms");
  assert.equal(runSync(store.gistTreeSteps(disk.ops)), tree);

  // A clone shares the root until its next edit. Its statement-visible
  // tree still lacks the reinserted key when the serializer runs.
  const next = snap.clone();
  assert.ok(runSync(next.indexStore("rooms").insertIndexEntrySteps(keys[0]!, meter)));
  assert.equal(next.gistTreeFor("rooms"), tree);
  const image = toImage(next, PAGE, next.txid);
  const copied = loadEngine(image).committed.indexStore("rooms").diskGist!;
  let count = 0;
  runSync(walkDiskGistSteps(copied, { leaf: () => count++ }));
  assert.equal(count, keys.length);
  assert.equal(runSync(store.gistTreeSteps(disk.ops)), tree);
});

// A row whose storage key leaves no room for its leaf entry is refused on every path that adds an entry: a
// bulk build, an edit of an established tree, and CREATE INDEX (gist.md §4.1). The corpus has no setting
// for the page size.
test("an entry longer than a node is refused", () => {
  const db = createMemoryDatabase({ pageSize: 256 });
  const run = (sql: string) => db.session({}).execute(sql);
  const insert = (first: number, last: number, length: number) =>
    `INSERT INTO t SELECT repeat('k', ${length - 1}) || g, int4range(g, g + 2) FROM generate_series(${first}, ${last}) g`;
  const longest = 185;
  run("CREATE TABLE t (id text PRIMARY KEY, r int4range)");
  run("CREATE INDEX t_r ON t USING gist (r)");
  assert.equal(
    errCode(() => run(insert(1, 9, longest + 1))),
    "54000",
  );
  run(insert(1, 9, longest));
  assert.equal(
    errCode(() => run(insert(1, 9, longest + 1))),
    "54000",
  );
  run(insert(1, 9, longest - 1));
  run("DROP INDEX t_r");
  run(insert(1, 1, longest + 1));
  assert.equal(
    errCode(() => run("CREATE INDEX t_r ON t USING gist (r)")),
    "54000",
  );
  run(`DELETE FROM t WHERE length(id) > ${longest}`);
  run("CREATE INDEX t_r ON t USING gist (r)");
  const report = db.integrityCheck("main", { level: "full" });
  assert.deepEqual([report.findings, report.skipped], [[], []]);
});
