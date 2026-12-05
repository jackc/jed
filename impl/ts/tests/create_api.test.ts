// The three lifecycle constructors (spec/design/api.md §2.1, §2.1.1): createDatabase(path, opts)
// makes a new file, createMemoryDatabase(opts) a new in-memory database. Host-API surface the corpus
// cannot express (CLAUDE.md §7): the option checks and their order, and that a created handle takes
// its open settings (cacheBytes, workMem) exactly as an opened one does.

import assert from "node:assert/strict";
import { existsSync, mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import {
  createDatabase as createAsync,
  createMemoryDatabase as createMemoryAsync,
  openDatabase as openAsync,
} from "../src/async/node.ts";
import { DEFAULT_CACHE_BYTES } from "../src/paging.ts";
import { DEFAULT_WORK_MEM } from "../src/spill.ts";
import {
  createDatabase,
  createMemoryDatabase,
  Database,
  EngineError,
  openDatabase,
} from "../src/lib.ts";

function failure(f: () => unknown): { code: string; message: string } {
  try {
    f();
  } catch (e) {
    if (e instanceof EngineError) return { code: e.code(), message: e.message };
    throw e;
  }
  assert.fail("expected an EngineError");
}

async function asyncFailure(p: Promise<unknown>): Promise<{ code: string; message: string }> {
  try {
    await p;
  } catch (e) {
    if (e instanceof EngineError) return { code: e.code(), message: e.message };
    throw e;
  }
  assert.fail("expected an EngineError");
}

// pool and workMem read the handle's storage engine through its internals (a test probe, not an
// API): its buffer pool, and the work-memory budget the open settings put on its session.
type Internals = {
  core: {
    storage: {
      paging: { capacity(): number; residentBytes(): number; residentLeaves(): number } | null;
      session: { workMem: number };
    };
  };
};
function pool(db: Database): {
  capacity(): number;
  residentBytes(): number;
  residentLeaves(): number;
} {
  return (db as unknown as Internals).core.storage.paging!;
}
function workMem(db: Database): number {
  return (db as unknown as Internals).core.storage.session.workMem;
}

function withDir(f: (dir: string) => void): void {
  const dir = mkdtempSync(join(tmpdir(), "jed-create-api-"));
  try {
    f(dir);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
}

test("createDatabase refuses an empty path with 22023", () => {
  // The empty path is checked first, before readOnly and the page size.
  for (const opts of [{}, { readOnly: true }, { pageSize: 1000 }]) {
    assert.deepEqual(
      failure(() => createDatabase("", opts)),
      { code: "22023", message: "22023: database path must not be empty" },
    );
  }
});

test("createDatabase refuses readOnly with 22023 and creates no file", () => {
  withDir((dir) => {
    const path = join(dir, "ro.jed");
    // readOnly is checked before the page size.
    for (const opts of [{ readOnly: true }, { readOnly: true, pageSize: 1000 }]) {
      assert.deepEqual(
        failure(() => createDatabase(path, opts)),
        { code: "22023", message: "22023: a database cannot be created read-only" },
      );
      assert.ok(!existsSync(path), "a refused create leaves no file");
    }
    // readOnly: false is the default and creates normally.
    createDatabase(path, { readOnly: false }).close();
    assert.ok(existsSync(path));
  });
});

test("createDatabase checks the page size before creating the file", () => {
  withDir((dir) => {
    const path = join(dir, "ps.jed");
    assert.equal(failure(() => createDatabase(path, { pageSize: 1000 })).code, "0A000");
    assert.ok(!existsSync(path));
  });
});

test("a created file's handle takes cacheBytes and workMem as an open does", () => {
  withDir((dir) => {
    for (const locking of ["auto", "exclusive", "none"] as const) {
      const path = join(dir, `cache-${locking}.jed`);
      const budget = 4 * 256;
      const db = createDatabase(path, {
        pageSize: 256,
        cacheBytes: budget,
        workMem: 1 << 20,
        locking,
      });
      try {
        assert.equal(pool(db).capacity(), budget, locking);
        assert.equal(workMem(db), 1 << 20, locking);
        db.execute("CREATE TABLE t (k i32 PRIMARY KEY, v text)");
        db.execute("INSERT INTO t SELECT g, repeat('x', 40) FROM generate_series(1, 2000) g");
        const row = db.get("SELECT count(*) AS n, sum(k) AS s FROM t");
        assert.equal(row!.n, 2000n);
        // The pool holds at most its budget, or a single leaf whatever the budget (pager.md §3).
        const p = pool(db);
        assert.ok(
          p.residentBytes() <= budget || p.residentLeaves() === 1,
          `${p.residentLeaves()} leaves hold ${p.residentBytes()} bytes`,
        );
      } finally {
        db.close();
      }
      // The defaults match open's: an unset cacheBytes is DEFAULT_CACHE_BYTES and a zero workMem
      // is the default budget, not unlimited.
      const other = join(dir, `default-${locking}.jed`);
      const d = createDatabase(other, { workMem: 0, locking });
      try {
        assert.equal(pool(d).capacity(), DEFAULT_CACHE_BYTES);
        assert.equal(workMem(d), DEFAULT_WORK_MEM);
      } finally {
        d.close();
      }
      // The file reopens with its rows.
      const re = openDatabase(path, { locking });
      try {
        assert.equal(re.get("SELECT count(*) AS n FROM t")!.n, 2000n);
      } finally {
        re.close();
      }
    }
  });
});

test("createMemoryDatabase round-trips rows at its page size and storage limit", () => {
  const db = createMemoryDatabase({ pageSize: 1024 });
  try {
    db.execute("CREATE TABLE t (k i32 PRIMARY KEY, v text)");
    db.execute("INSERT INTO t VALUES (1, 'one'), (2, 'two')");
    assert.deepEqual(db.all("SELECT k, v FROM t ORDER BY k"), [
      { k: 1n, v: "one" },
      { k: 2n, v: "two" },
    ]);
    const image = db.serialize("main");
    assert.equal(image.length % 1024, 0, "the image is laid out at the create's page size");
    const copy = Database.deserialize(image);
    try {
      assert.equal(copy.get("SELECT count(*) AS n FROM t")!.n, 2n);
    } finally {
      copy.close();
    }
  } finally {
    db.close();
  }
  const limited = createMemoryDatabase({ maxStorageBytes: 1n });
  try {
    assert.equal(
      failure(() => limited.execute("CREATE TABLE t (k i32 PRIMARY KEY)")).code,
      "54P06",
    );
  } finally {
    limited.close();
  }
  assert.equal(failure(() => createMemoryDatabase({ pageSize: 100 })).code, "0A000");
});

test("async createDatabase and createMemoryDatabase follow the same rules", async () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-create-api-async-"));
  try {
    assert.deepEqual(await asyncFailure(createAsync("")), {
      code: "22023",
      message: "22023: database path must not be empty",
    });
    const path = join(dir, "a.jed");
    assert.deepEqual(await asyncFailure(createAsync(path, { readOnly: true })), {
      code: "22023",
      message: "22023: a database cannot be created read-only",
    });
    assert.ok(!existsSync(path));

    const db = await createAsync(path, { pageSize: 1024, cacheBytes: 64 * 1024 });
    try {
      await db.execute("CREATE TABLE t (k i32 PRIMARY KEY)");
      await db.execute("INSERT INTO t VALUES (1), (2), (3)");
    } finally {
      await db.close();
    }
    assert.equal((await asyncFailure(createAsync(path))).code, "58P02");
    const reopened = await openAsync(path);
    try {
      assert.equal((await reopened.get("SELECT count(*) AS n FROM t"))!.n, 3n);
    } finally {
      await reopened.close();
    }

    const memory = await createMemoryAsync({ pageSize: 512 });
    try {
      await memory.execute("CREATE TABLE m (k i32 PRIMARY KEY)");
      await memory.execute("INSERT INTO m VALUES (7)");
      assert.equal((await memory.get("SELECT k FROM m"))!.k, 7n);
      assert.equal((await memory.serialize("main")).length % 512, 0);
    } finally {
      await memory.close();
    }
    assert.equal((await asyncFailure(createMemoryAsync({ pageSize: 100 }))).code, "0A000");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// cacheBytes 0 is the default budget, never a one-leaf cache (api.md §2.1): the options-0-is-default
// rule workMem follows, uniform across cores.
test("cacheBytes 0 selects the default buffer-pool budget on create and open", () => {
  withDir((dir) => {
    const path = join(dir, "cache0.jed");
    const created = createDatabase(path, { cacheBytes: 0, locking: "none", skipFsync: true });
    assert.equal(pool(created).capacity(), DEFAULT_CACHE_BYTES);
    created.close();
    const opened = openDatabase(path, { cacheBytes: 0, locking: "none", skipFsync: true });
    assert.equal(pool(opened).capacity(), DEFAULT_CACHE_BYTES);
    opened.close();
  });
});
