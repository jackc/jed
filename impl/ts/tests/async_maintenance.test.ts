// Host maintenance on the public async API (spec/design/ts-runtime.md §10; api.md §2.6 and
// §2.10 and Encryption at rest): compact, backup, changeCredential and rekey cross the worker boundary to the same engine
// calls the synchronous API makes. The engine contract itself is tested in encryption.test.ts and the
// compaction tests; these exercise the transport, the never-waits rule against the worker's own
// sessions and cursors, and SQLSTATEs surviving the boundary. Host-API surface (CLAUDE.md §10).
import assert from "node:assert/strict";
import { mkdtempSync, rmSync, statSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";
import {
  type Argon2Params,
  type AsyncDatabase,
  createDatabase,
  createMemoryDatabase,
  type Credential,
  EngineError,
  openDatabase,
  TransportError,
} from "../src/async/node.ts";

const PAGE = 1024;
const KEY: Credential = { key: new Uint8Array(32).fill(0x4a) };
const SMALL_KDF: Argon2Params = { memoryKib: 64, iterations: 1, parallelism: 1 };

const scratch = mkdtempSync(join(tmpdir(), "jed-async-maintenance-"));
after(() => rmSync(scratch, { recursive: true, force: true }));

function sqlstate(code: string): (error: unknown) => boolean {
  return (error) => {
    assert.ok(error instanceof EngineError, String(error));
    assert.equal(error.code(), code);
    return true;
  };
}

async function count(db: AsyncDatabase): Promise<bigint> {
  const row = await db.get("SELECT count(*) AS n FROM t");
  return row!.n as bigint;
}

async function populate(db: AsyncDatabase): Promise<void> {
  await db.executeScript(
    "CREATE TABLE t (id i64 PRIMARY KEY, note text);" +
      "INSERT INTO t SELECT g, 'secret-' || g FROM generate_series(1, 2000) g",
  );
}

test("compact returns dead pages and never waits for a session", async () => {
  const path = join(scratch, "compact.jed");
  const db = await createDatabase(path, { pageSize: PAGE, skipFsync: true });
  try {
    await populate(db);
    await db.execute("DELETE FROM t WHERE id > 100");
    const before = statSync(path).size;

    // A write transaction or an open cursor on another session is 55006, as on the sync API.
    const session = await db.session();
    const tx = await session.begin();
    await tx.execute("INSERT INTO t VALUES (5000, 'pending')");
    await assert.rejects(db.compact("main"), sqlstate("55006"));
    await tx.rollback();
    const rows = await db.query("SELECT id FROM t");
    await assert.rejects(db.compact("main"), sqlstate("55006"));
    await rows.close();
    await session.close();

    await assert.rejects(db.compact("nope"), sqlstate("42704"));
    await assert.rejects(
      db.compact(7 as unknown as string),
      (error: unknown) => error instanceof TransportError && error.code === "PROTOCOL",
    );

    await db.compact("main");
    assert.ok(statSync(path).size < before, `${statSync(path).size} >= ${before}`);
    assert.equal(await count(db), 100n);
    await db.execute("INSERT INTO t VALUES (6000, 'after')");
  } finally {
    await db.close();
  }
  const reopened = await openDatabase(path, { skipFsync: true });
  try {
    assert.equal(await count(reopened), 101n);
  } finally {
    await reopened.close();
  }
});

// backup (api.md §2.10) crosses the worker boundary to the engine's synchronous backup.
test("backup writes both forms while the database stays open", async () => {
  const path = join(scratch, "backup-source.jed");
  const db = await createDatabase(path, { pageSize: PAGE, skipFsync: true });
  try {
    await populate(db);
    await db.execute("DELETE FROM t WHERE id > 100");

    // An open write transaction and an open cursor do not block a backup, and the pending row is
    // not in the copy.
    const session = await db.session();
    const tx = await session.begin();
    await tx.execute("INSERT INTO t VALUES (5000, 'pending')");
    const rows = await db.query("SELECT id FROM t");
    const sizes: number[] = [];
    for (const form of ["page_identical", "compacted"] as const) {
      const dest = join(scratch, `backup.${form}.jed`);
      await db.backup(dest, form);
      sizes.push(statSync(dest).size);
      await assert.rejects(db.backup(dest, form), sqlstate("58P02"));
      const copy = await openDatabase(dest, { skipFsync: true });
      try {
        assert.equal(await count(copy), 100n, form);
      } finally {
        await copy.close();
      }
    }
    assert.ok(sizes[1]! < sizes[0]!, `compacted ${sizes[1]} >= page-identical ${sizes[0]}`);
    await rows.close();
    await tx.rollback();
    await session.close();

    const fresh = join(scratch, "backup-refused.jed");
    await assert.rejects(db.backup(fresh, "full" as "compacted"), sqlstate("22023"));
    await assert.rejects(
      db.backup(7 as unknown as string, "compacted"),
      (error: unknown) => error instanceof TransportError && error.code === "PROTOCOL",
    );
    await assert.rejects(
      db.backup(fresh, 7 as unknown as "compacted"),
      (error: unknown) => error instanceof TransportError && error.code === "PROTOCOL",
    );
    assert.throws(() => statSync(fresh), "a refused backup left a destination");
  } finally {
    await db.close();
  }
});

// The durable floor on the async API (api.md §2.9, §2.11): dataVersion, durableVersion, waitDurable,
// flush and the commitDurability session setting reach the same engine calls as the synchronous API, whose contract
// batched_durability.test.ts covers.
test("the durable floor crosses the worker boundary", async () => {
  const path = join(scratch, "floor.jed");
  const db = await createDatabase(path, {
    pageSize: PAGE,
    skipFsync: true,
    synchronous: "off",
    flushIntervalMs: 0,
    locking: "none",
  });
  try {
    assert.equal(await db.dataVersion("main"), 1n);
    assert.equal(await db.durableVersion("main"), 1n);
    await db.execute("CREATE TABLE t (id i64 PRIMARY KEY, note text)");
    await db.execute("INSERT INTO t VALUES (1, 'a')");
    const committed = await db.dataVersion("main");
    assert.equal(committed, 3n);
    assert.equal(await db.durableVersion("main"), 1n);
    assert.equal(await db.waitDurable("main", committed), true);
    assert.equal(await db.durableVersion("main"), committed);
    await assert.rejects(db.waitDurable("main", committed + 1n), sqlstate("22023"));

    await db.execute("INSERT INTO t VALUES (2, 'b')");
    assert.equal(await db.durableVersion("main"), 3n);
    await db.flush("main");
    assert.equal(await db.durableVersion("main"), 4n);

    // A local session's commits return durable; the setting can change between commits.
    const session = await db.session({ commitDurability: "local" });
    try {
      await session.execute("INSERT INTO t VALUES (3, 'c')");
      assert.equal(await db.durableVersion("main"), 5n);
      const tx = await session.begin();
      await tx.execute("INSERT INTO t VALUES (4, 'd')");
      assert.equal(await db.durableVersion("main"), 5n);
      await tx.commit();
      assert.equal(await db.durableVersion("main"), 6n);
      await session.configure({ commitDurability: "visible" });
      await session.execute("INSERT INTO t VALUES (5, 'e')");
      assert.equal(await db.durableVersion("main"), 6n);
      await session.configure({ commitDurability: "local" });
      await session.execute("INSERT INTO t VALUES (6, 'f')");
      assert.equal(await db.durableVersion("main"), 8n);
      assert.equal(await db.dataVersion("main"), 8n);
      await assert.rejects(
        session.configure({ commitDurability: "eventually" as "local" }),
        sqlstate("22023"),
      );
    } finally {
      await session.close();
    }
    await assert.rejects(
      db.session({ commitDurability: "eventually" as "local" }),
      sqlstate("22023"),
    );

    await assert.rejects(db.durableVersion("temp"), sqlstate("42704"));
    await assert.rejects(db.dataVersion("temp"), sqlstate("42704"));
    await assert.rejects(
      db.dataVersion(7 as unknown as string),
      (error: unknown) => error instanceof TransportError && error.code === "PROTOCOL",
    );
    await assert.rejects(db.flush("nope"), sqlstate("42704"));
    await assert.rejects(
      db.durableVersion(7 as unknown as string),
      (error: unknown) => error instanceof TransportError && error.code === "PROTOCOL",
    );
    await assert.rejects(
      db.waitDurable("main", 7 as unknown as bigint),
      (error: unknown) => error instanceof TransportError && error.code === "PROTOCOL",
    );
    assert.equal(await count(db), 6n);
  } finally {
    await db.close();
  }

  // An opened handle's floor is unknown until its first barrier, which a flush runs.
  const reopened = await openDatabase(path, {
    skipFsync: true,
    synchronous: "off",
    locking: "none",
  });
  try {
    assert.equal(await reopened.durableVersion("main"), 0n);
    await reopened.flush("main");
    assert.equal(await reopened.durableVersion("main"), 8n);
  } finally {
    await reopened.close();
  }
});

test("an in-memory database is durable at its committed txid", async () => {
  const db = await createMemoryDatabase();
  try {
    const session = await db.session({ commitDurability: "local" });
    try {
      await session.execute("CREATE TABLE t (id i64 PRIMARY KEY, note text)");
      await session.execute("INSERT INTO t VALUES (1, 'a')");
    } finally {
      await session.close();
    }
    const floor = await db.durableVersion("main");
    assert.equal(floor, await db.dataVersion("main"));
    assert.equal(await db.waitDurable("main", floor), true);
    await assert.rejects(db.waitDurable("main", floor + 1n), sqlstate("22023"));
    await db.flush("main");
    assert.equal(await db.durableVersion("main"), floor);
  } finally {
    await db.close();
  }
});

test("an in-memory database has only the compacted backup", async () => {
  const db = await createMemoryDatabase();
  try {
    await populate(db);
    await assert.rejects(
      db.backup(join(scratch, "memory.page_identical.jed"), "page_identical"),
      sqlstate("0A000"),
    );
    const dest = join(scratch, "memory.compacted.jed");
    await db.backup(dest, "compacted");
    const copy = await openDatabase(dest, { skipFsync: true });
    try {
      assert.equal(await count(copy), 2000n);
    } finally {
      await copy.close();
    }
  } finally {
    await db.close();
  }
});

test("an in-memory database compacts but has no credential", async () => {
  const db = await createMemoryDatabase();
  try {
    await populate(db);
    await db.execute("DELETE FROM t WHERE id > 10");
    await db.compact("main");
    assert.equal(await count(db), 10n);
    await assert.rejects(db.changeCredential("main", KEY), sqlstate("55000"));
    await assert.rejects(db.rekey("main", KEY), sqlstate("55000"));
  } finally {
    await db.close();
  }
});

test("changeCredential rewraps the key so only the new credential opens the file", async () => {
  const path = join(scratch, "credential.jed");
  const pass: Credential = { passphrase: "new passphrase" };
  const db = await createDatabase(path, { pageSize: PAGE, skipFsync: true, credential: KEY });
  try {
    await populate(db);
    const session = await db.session();
    const tx = await session.begin();
    await assert.rejects(db.changeCredential("main", pass, SMALL_KDF), sqlstate("55006"));
    await tx.rollback();
    await session.close();
    await assert.rejects(
      db.changeCredential("main", { key: new Uint8Array(16) }),
      sqlstate("22023"),
    );
    await assert.rejects(
      db.changeCredential("main", null as unknown as Credential),
      sqlstate("22023"),
    );
    await assert.rejects(
      db.changeCredential("main", pass, { memoryKib: 1, iterations: 1, parallelism: 1 }),
      sqlstate("22023"),
    );
    await assert.rejects(db.changeCredential("nope", pass, SMALL_KDF), sqlstate("42704"));

    await db.changeCredential("main", pass, SMALL_KDF);
    // The handle keeps its data key: it reads and writes on.
    await db.execute("INSERT INTO t VALUES (5000, 'after')");
  } finally {
    await db.close();
  }
  await assert.rejects(openDatabase(path, { skipFsync: true, credential: KEY }), sqlstate("28P01"));
  const reopened = await openDatabase(path, { skipFsync: true, credential: pass });
  try {
    assert.equal(await count(reopened), 2001n);
  } finally {
    await reopened.close();
  }
  const plain = await createDatabase(join(scratch, "plain.jed"), { skipFsync: true });
  try {
    await assert.rejects(plain.changeCredential("main", KEY), sqlstate("28P03"));
  } finally {
    await plain.close();
  }
});

test("rekey encrypts, rotates and decrypts through the worker", async () => {
  const path = join(scratch, "rekey.jed");
  let db = await createDatabase(path, { pageSize: PAGE, skipFsync: true });
  try {
    await populate(db);
    // A handle whose scratch files are plaintext cannot encrypt.
    await assert.rejects(db.rekey("main", KEY), sqlstate("55000"));
  } finally {
    await db.close();
  }

  db = await openDatabase(path, { skipFsync: true, scratchEncryption: "on" });
  try {
    const rows = await db.query("SELECT id FROM t");
    await assert.rejects(db.rekey("main", KEY), sqlstate("55006"));
    await rows.close();
    await db.rekey("main", KEY);
    assert.equal(await count(db), 2000n);
  } finally {
    await db.close();
  }
  await assert.rejects(openDatabase(path, { skipFsync: true }), sqlstate("28P02"));

  const pass: Credential = { passphrase: "rotated" };
  db = await openDatabase(path, { skipFsync: true, credential: KEY });
  try {
    await db.rekey("main", pass, SMALL_KDF);
    await db.execute("INSERT INTO t VALUES (5000, 'after')");
  } finally {
    await db.close();
  }
  await assert.rejects(openDatabase(path, { skipFsync: true, credential: KEY }), sqlstate("28P01"));

  db = await openDatabase(path, { skipFsync: true, credential: pass });
  try {
    await db.rekey("main", null);
  } finally {
    await db.close();
  }
  await assert.rejects(
    openDatabase(path, { skipFsync: true, credential: pass }),
    sqlstate("28P03"),
  );
  db = await openDatabase(path, { skipFsync: true });
  try {
    assert.equal(await count(db), 2001n);
    assert.deepEqual(await db.get("SELECT note FROM t WHERE id = 5000"), { note: "after" });
  } finally {
    await db.close();
  }
});

test("a read-only handle refuses maintenance", async () => {
  const path = join(scratch, "readonly.jed");
  const db = await createDatabase(path, { pageSize: PAGE, skipFsync: true, credential: KEY });
  await populate(db);
  await db.close();
  const ro = await openDatabase(path, { readOnly: true, credential: KEY });
  try {
    await assert.rejects(ro.compact("main"), sqlstate("25006"));
    await assert.rejects(ro.changeCredential("main", KEY), sqlstate("25006"));
    await assert.rejects(ro.rekey("main", null), sqlstate("25006"));
    // It runs no barrier either: its floor stays unknown, and a wait above it fails at once.
    await ro.flush("main");
    assert.equal(await ro.durableVersion("main"), 0n);
    assert.equal(await ro.waitDurable("main", 0n), true);
    await assert.rejects(ro.waitDurable("main", await ro.dataVersion("main")), sqlstate("25006"));
  } finally {
    await ro.close();
  }
});
