// SQL cannot observe physical page reads. Count them at the block-store seam
// over an image with no manifest, so recovery doesn't contribute any reads.
import assert from "node:assert/strict";
import { test } from "node:test";
import { loadEnginePaged, toImage } from "../src/format.ts";
import { PAGE_GIST_INTERIOR, PAGE_GIST_LEAF } from "../src/gist.ts";
import { MemoryBlockStore } from "../src/memoryblockstore.ts";
import { Pager } from "../src/pager.ts";
import { SharedPaging } from "../src/paging.ts";
import { Engine, execute } from "../src/tooling.ts";

const PAGE = 512;

class CountingStore extends MemoryBlockStore {
  readonly gistPages = new Set<number>();
  reads = 0;

  constructor(image: Uint8Array) {
    super(image);
    for (let off = 2 * PAGE; off < image.length; off += PAGE) {
      if (image[off] === PAGE_GIST_INTERIOR || image[off] === PAGE_GIST_LEAF)
        this.gistPages.add(off / PAGE);
    }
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
