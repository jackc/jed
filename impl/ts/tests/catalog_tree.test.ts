// The catalog tree (catalog_tree.ts; spec/fileformat/format.md *Catalog*). These cover what the corpus
// cannot express and the simulator's small catalogs may not reach: which pages a commit writes for the
// catalog, the deferral and migration steps, and a from-scratch image's catalog. Mirrors
// impl/go/catalog_tree_test.go and impl/rust/src/catalog_tree_tests.rs.

import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";
import { NO_TAG } from "../src/cap.ts";
import { CAT_STORE_KEY, catMigrateTarget, catTreeVerify } from "../src/catalog_tree.ts";
import type { Engine, Snapshot } from "../src/executor.ts";
import { PageAlloc, toImage } from "../src/format.ts";
import { backupForTesting, createDatabase, type Database, openDatabase } from "../src/tooling.ts";
import { onDiskRef, type PNode, residentRef } from "../src/pmap.ts";
import { beginPass, type DeferPlan, planCatalog, RemapState } from "../src/remap.ts";
import { byteaValue } from "../src/value.ts";

const PAGE = 4096;

const scratch = mkdtempSync(join(tmpdir(), "jed-catalog-tree-"));
after(() => rmSync(scratch, { recursive: true, force: true }));

// Every sync in these tests is checked against a full encoding of the catalog.
catTreeVerify.enabled = true;
after(() => {
  catTreeVerify.enabled = false;
});

function committed(db: Database): Snapshot {
  return (db as unknown as { core: { committed: Snapshot } }).core.committed;
}

function storage(db: Database): Engine {
  return (db as unknown as { core: { storage: Engine } }).core.storage;
}

function catRoot(db: Database): PNode | null {
  return committed(db).stores.get(CAT_STORE_KEY)?.treeRoot() ?? null;
}

// catTreeInteriors is the pages of the committed catalog tree's interior nodes, and its node count.
function catTreeInteriors(db: Database): { interiors: Set<number>; nodes: number } {
  const interiors = new Set<number>();
  let nodes = 0;
  const walk = (n: PNode): void => {
    nodes++;
    if (n.children.length === 0) return;
    interiors.add(n.page);
    for (const c of n.children) {
      if (c.node === null) nodes++;
      else walk(c.node);
    }
  };
  const root = catRoot(db);
  if (root !== null) walk(root);
  return { interiors, nodes };
}

function assertClean(db: Database, when: string): void {
  const r = db.integrityCheck("main", { maxFindings: 0, constraints: true });
  assert.deepEqual(r.findings, [], when);
}

function pad(i: number): string {
  return String(i).padStart(2, "0");
}

// A catalog of several levels, with a body on an overflow chain: its interiors keep their page while
// state entries change under them, a catalog page at the top of the file moves so the file can
// shorten, and the file reopens to the same catalog.
test("the catalog tree defers and migrates", () => {
  const path = join(scratch, "catalog-tree.jed");
  let db = createDatabase({ path, pageSize: PAGE, skipFsync: true });
  let s = db.session();
  for (let i = 0; i < 60; i++) {
    s.execute(`CREATE TABLE w${pad(i)} (id i64 PRIMARY KEY, a text, b i64, c text)`);
    s.execute(
      `INSERT INTO w${pad(i)} SELECT g, 'v' || g, g % 13, lpad(g::text, 20, 'q') FROM generate_series(1, 300) g`,
    );
    s.execute(`ANALYZE w${pad(i)}`);
  }
  // A view definition longer than a page: its body goes to an overflow chain.
  const literals = Array.from({ length: 900 }, (_, i) => `'literal-${String(i).padStart(4, "0")}'`);
  s.execute(`CREATE VIEW longv AS SELECT id FROM w00 WHERE a IN (${literals.join(", ")})`);
  s.execute("CREATE SEQUENCE sq");
  s.execute("CREATE TABLE t (id i64 PRIMARY KEY, pad text, n i64)");
  s.execute(
    "INSERT INTO t SELECT g, lpad(g::text, 300, 'x'), g % 7 FROM generate_series(1, 2000) g",
  );
  s.execute("CREATE TABLE small (id i64 PRIMARY KEY, n i64)");
  s.execute("INSERT INTO small SELECT g, g FROM generate_series(1, 5) g");
  s.execute("CREATE TABLE big (id i64 PRIMARY KEY, pad text)");
  s.execute("INSERT INTO big SELECT g, lpad(g::text, 300, 'z') FROM generate_series(1, 20000) g");
  s.close();
  db.close();

  db = openDatabase(path, { skipFsync: true });
  const shape = catTreeInteriors(db);
  assert.ok(
    shape.interiors.size > 0 && shape.nodes >= 8,
    `the catalog should be a tree of several levels: ${shape.nodes} nodes`,
  );
  assertClean(db, "after reopen");
  s = db.session();
  s.execute("DROP TABLE big");
  const peak = db.pageCount;
  let deferredCatalog = false;
  let retainedRoot = 0;
  for (let k = 0; k < 900; k++) {
    const before = catTreeInteriors(db).interiors;
    const rootBefore = catRoot(db)!.page;
    // The self-check encodes the whole catalog; on this one it is taken every thirtieth commit.
    catTreeVerify.enabled = k % 30 === 0;
    if (k % 3 === 0) {
      s.execute(
        `UPDATE t SET pad = 'r${k}' || repeat('y', 200), n = n + 7 WHERE id = ${1 + (k % 2000)}`,
      );
    } else if (k % 3 === 1) {
      s.execute(`INSERT INTO small VALUES (${1000 + k}, ${k})`);
    } else {
      s.query("SELECT nextval('sq')").close();
    }
    // A catalog interior that keys a remap entry kept its page while a child under it moved.
    for (const p of storage(db).paging!.remap().parents()) {
      if (before.has(p)) deferredCatalog = true;
    }
    if (k % 3 !== 0 && catRoot(db)!.page === rootBefore) retainedRoot++;
  }
  catTreeVerify.enabled = true;
  assert.ok(deferredCatalog, "no commit deferred a catalog interior");
  assert.ok(retainedRoot > 0, "every state change moved the catalog tree's root");
  assert.ok(db.pageCount < peak, `the file never shortened after the drop: ${db.pageCount}`);
  assertClean(db, "after the commits");
  // nextval advances between the two reads, so it is left out of the comparison.
  const count = (db: Database): string => {
    const q = db.session();
    try {
      const rows = q.query(
        "SELECT (SELECT count(*) FROM small), (SELECT sum(n) FROM t), (SELECT count(*) FROM longv)",
      );
      try {
        return JSON.stringify([...rows], (_, v) => (typeof v === "bigint" ? v.toString() : v));
      } finally {
        rows.close();
      }
    } finally {
      q.close();
    }
  };
  const want = count(db);
  s.close();
  db.close();
  db = openDatabase(path, { skipFsync: true });
  try {
    assertClean(db, "after the second reopen");
    assert.equal(count(db), want, "after reopen");

    // A page-identical backup copies the catalog tree's nodes and the overflow chain of the long
    // view's body with everything else (spec/pageservice/README.md §6.6).
    const dest = join(scratch, "catalog-tree-backup.jed");
    backupForTesting(db, dest, true);
    const cp = openDatabase(dest, { skipFsync: true });
    try {
      assertClean(cp, "the backup");
      const q = cp.session();
      const rows = q.query("SELECT count(*) FROM longv");
      assert.equal([...rows].length, 1, "the backup's long view");
      rows.close();
      q.close();
    } finally {
      cp.close();
    }
  } finally {
    db.close();
  }
});

// The storage limit's repair exemption (memory.md §8.3) must not admit a commit that grows the
// catalog, and a commit keeps that fact when forced compaction makes it plan a second time: the second
// plan finds the catalog tree already edited.
test("catalog growth survives a second plan", () => {
  const db = createDatabase({});
  const s = db.session();
  s.execute("CREATE TABLE t (id i32 PRIMARY KEY, v text)");
  s.execute("INSERT INTO t SELECT g, lpad(g::text, 1000, 'x') FROM generate_series(0, 199) g");
  // The update leaves its old path dead until a compaction lists it.
  s.execute("UPDATE t SET v = v || 'y' WHERE id < 20");
  db.setMaxStorageBytes("main", db.storageBytes("main"));
  // A view whose definition needs more pages than the compaction frees. It stages no row. Eight long
  // literals rather than the Go test's four hundred: this core's selectivity estimate is exponential
  // in the length of an IN list.
  let x = 88172645463325252n;
  const mask = (1n << 64n) - 1n;
  const literals: string[] = [];
  for (let i = 0; i < 8; i++) {
    let lit = "";
    for (let j = 0; j < 1600; j++) {
      x ^= (x << 13n) & mask;
      x ^= x >> 7n;
      x ^= (x << 17n) & mask;
      lit += x.toString(16).padStart(16, "0");
    }
    literals.push(`'${lit}'`);
  }
  assert.throws(
    () => s.execute(`CREATE VIEW wide AS SELECT id FROM t WHERE v IN (${literals.join(", ")})`),
    (e: unknown) => e instanceof Error && e.message.startsWith("54P06"),
  );
  s.close();
  db.close();
});

// A catalog page at the migration page is moved only when the commit's next page is lower: with reuse
// held back, or every free page outside the pending batch's allowance, the move would land it at the
// top of the file again.
test("the migration target needs a lower page", () => {
  const M = 9;
  const cases: [string, number, PageAlloc, number][] = [
    ["a free page below", M, new PageAlloc([3, 5], 10, true), M],
    ["reuse held back", M, new PageAlloc([3, 5], 10, false), 0],
    ["no free page allowed", M, new PageAlloc([3, 5], 10, true, new Set()), 0],
    ["one allowed, after a skipped one", M, new PageAlloc([3, 5], 10, true, new Set([5])), M],
    ["no migration page", 0, new PageAlloc([3], 10, true), 0],
  ];
  const taken = new PageAlloc([3, 5], 10, true);
  taken.take();
  taken.take();
  cases.push(["the free pages already taken", M, taken, 0]);
  for (const [name, m, alloc, want] of cases) {
    const { cursor, next } = alloc;
    assert.equal(catMigrateTarget(m, alloc), want, name);
    assert.ok(
      alloc.cursor === cursor && alloc.next === next && alloc.remaining().length <= 2,
      `${name}: the check consumed a page`,
    );
  }
});

// planCatalog on a catalog root interior (persisted at page 10) under which one leaf moved. With room
// in the list the root keeps its page and takes an entry; with none the catalog retains nothing and
// the entries its old root keyed are dropped, while another tree's entry is left alone.
test("planCatalog retains or falls back", () => {
  const prevRoot: PNode = {
    keys: [Uint8Array.of(5)],
    vals: [],
    weights: [],
    children: [onDiskRef(20), onDiskRef(21)],
    page: 10,
  };
  const newRoot = (sameKeys: boolean): PNode => {
    const dirtyLeaf: PNode = {
      keys: [Uint8Array.of(1)],
      vals: [[byteaValue(new Uint8Array(0))]],
      weights: [1],
      children: [],
      page: 0,
    };
    return {
      keys: [Uint8Array.of(5)],
      vals: [],
      weights: [],
      children: [residentRef(dirtyLeaf), onDiskRef(21)],
      page: 0,
      origin: { page: 10 },
      sameKeys,
    };
  };
  const pass = (capacity: number) => {
    const e = new RemapState();
    e.set(10, 1, { page: 21, tag: NO_TAG }); // the committed list: slot 1 of the old root moved earlier
    e.set(77, 0, { page: 78, tag: NO_TAG }); // another tree's entry
    const plan: DeferPlan = {
      remap: e,
      retain: new Set(),
      migrate: 0,
      capacity,
      catPrev: prevRoot,
      e0Parents: e.parents(),
    };
    return beginPass(plan);
  };

  let d = pass(3);
  planCatalog(d, newRoot(true));
  assert.ok(d.retain.has(10) && d.remap.size === 2 && d.remap.has(10, 1), "with room");

  d = pass(2); // (10,1) and (77,0) fill it; the new (10,0) does not fit
  planCatalog(d, newRoot(true));
  assert.equal(d.retain.size, 0, "without room the catalog retains nothing");
  assert.ok(
    d.remap.size === 1 && d.remap.has(77, 0),
    "without room the old root's entries go and the other tree's stays",
  );

  // A root written fresh for another reason (its separators changed) retires the old root too.
  d = pass(3);
  planCatalog(d, newRoot(false));
  assert.ok(
    d.retain.size === 0 && d.remap.size === 1 && d.remap.has(77, 0),
    "a root written fresh",
  );
});

// A from-scratch image builds its catalog tree from the catalog's entries (format.md *Catalog*), so
// two databases that hold the same catalog and rows have byte-identical images however their DDL was
// ordered and whatever else was created and dropped on the way.
test("a from-scratch image ignores the DDL history", () => {
  const TABLES = 30;
  const fill = (db: Database, i: number): void => {
    const s = db.session();
    s.execute(`CREATE TABLE h${pad(i)} (id i64 PRIMARY KEY, a text, b i64, c text)`);
    s.execute(
      `INSERT INTO h${pad(i)} SELECT g, 'v' || g, g % 13, lpad(g::text, 20, 'q') FROM generate_series(1, 300) g`,
    );
    s.close();
  };
  const run = (db: Database, sql: string): void => {
    const s = db.session();
    s.execute(sql);
    s.close();
  };
  const a = createDatabase({});
  for (let i = 0; i < TABLES; i++) fill(a, i);
  for (let i = 0; i < TABLES; i++) run(a, `ANALYZE h${pad(i)}`);

  const b = createDatabase({});
  for (let i = TABLES - 1; i >= 0; i--) {
    run(b, `CREATE TABLE scratch${pad(i)} (id i64 PRIMARY KEY, pad text)`);
    fill(b, i);
    if (i % 3 === 0) run(b, `ANALYZE h${pad(i)}`);
  }
  for (let i = 0; i < TABLES; i++) {
    run(b, `DROP TABLE scratch${pad(i)}`);
    run(b, `ANALYZE h${pad(i)}`);
  }

  assert.ok(catTreeInteriors(a).nodes >= 8, "the catalog should span several leaves");
  const ia = toImage(committed(a), 8192, 1n);
  const ib = toImage(committed(b), 8192, 1n);
  assert.equal(ia.length, ib.length, "image sizes differ");
  for (let off = 0; off < ia.length; off++) {
    if (ia[off] !== ib[off]) assert.fail(`images differ at byte ${off} (page ${off / 8192})`);
  }
  a.close();
  b.close();
});
