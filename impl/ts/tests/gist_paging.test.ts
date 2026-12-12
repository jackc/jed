// SQL cannot observe physical page reads. Count them at the block-store seam
// over an image with no manifest, so recovery doesn't contribute any reads.
import assert from "node:assert/strict";
import { test } from "node:test";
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
  execute(engine, "INSERT INTO t SELECT i, i FROM generate_series(1, 300) i");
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
    assert.equal(empty.gistHints, null);
    assert.equal(empty.diskGist, null);
    assert.ok(!engine.committed.gistRoots.has("rooms"));
    execute(engine, "INSERT INTO t VALUES (1, 1)");
    assert.equal(publishedPages(engine).size, 1);
  } finally {
    verifyLivePages.enabled = verify;
  }
});

test("staging uses the writer leaf store even before the next statement tree is published", () => {
  const snap = loadEngine(seed()).committed.clone();
  const store = snap.indexStore("rooms");
  const disk = store.diskGist!;
  const keys: Uint8Array[] = [];
  runSync(walkDiskGistSteps(disk, { leaf: (key) => keys.push(key) }));
  assert.ok(store.remove(keys[0]!));
  snap.rebuildGistTrees();
  const tree = snap.gistTreeFor("rooms");
  assert.equal(runSync(store.canonicalGistSteps(disk.ops)), tree);

  // A clone shares the build until its next edit. Its statement-visible
  // tree still lacks the reinserted key when the serializer runs.
  const next = snap.clone();
  assert.ok(next.indexStore("rooms").insert(keys[0]!, []));
  assert.equal(next.gistTreeFor("rooms"), tree);
  const image = toImage(next, PAGE, next.txid);
  const copied = loadEngine(image).committed.indexStore("rooms").diskGist!;
  let count = 0;
  runSync(walkDiskGistSteps(copied, { leaf: () => count++ }));
  assert.equal(count, keys.length);
  assert.equal(runSync(store.canonicalGistSteps(disk.ops)), tree);
});
