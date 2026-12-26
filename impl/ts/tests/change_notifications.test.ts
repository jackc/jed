// Change notifications — Database.dataVersion and the commit hook
// (spec/design/change-notifications.md). A host-API surface the corpus cannot reach (api.md is a
// per-core surface, conformance.md §1.2). One process opens a file once, so other processes' commits
// are the process corpus's change_notifications.process.toml. Mirrors
// impl/rust/tests/change_notifications.rs and impl/go/notify_test.go.

import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import {
  attachMemory,
  type CommitEvent,
  createDatabase,
  type Database,
  EngineError,
} from "../src/lib.ts";
import { Notifier } from "../src/notify.ts";
import { memDb } from "./mem_db.ts";

// render spells an event as one line: `database txid tables [schema]`, `?` for unknown tables.
function render(e: CommitEvent): string {
  const tables = e.tables === null ? "?" : e.tables.length === 0 ? "-" : e.tables.join(",");
  return `${e.database} ${e.txid} ${tables}${e.schemaChanged ? " schema" : ""}`;
}

// record installs a recording hook; the returned log drains with take.
function record(db: Database): string[] {
  const log: string[] = [];
  db.setCommitHook((e) => {
    log.push(render(e));
  });
  return log;
}

function take(log: string[]): string[] {
  return log.splice(0, log.length);
}

function code(fn: () => unknown): string {
  try {
    fn();
  } catch (error) {
    assert.ok(error instanceof EngineError);
    return error.code();
  }
  assert.fail("expected an error");
}

test("commits report their tables", () => {
  const db = memDb();
  db.execute("CREATE TABLE t (id i64 PRIMARY KEY, v i64)");
  db.execute("CREATE TABLE u (id i64 PRIMARY KEY, t_id i64 REFERENCES t ON DELETE CASCADE)");
  db.execute("CREATE SEQUENCE s");
  const base = db.dataVersion("main");
  const log = record(db);

  db.execute("INSERT INTO t VALUES (1, 1), (2, 2)");
  db.execute("INSERT INTO u VALUES (10, 1)");
  // A zero-row delete is an unchanged commit: no event, no new version.
  db.execute("DELETE FROM t WHERE id = 99");
  // Assigning a row its own value still rewrites it.
  db.execute("UPDATE t SET v = v WHERE id = 2");
  // A foreign-key cascade changes the referencing table too.
  db.execute("DELETE FROM t WHERE id = 1");
  // A catalog-only change lists no table.
  db.execute("CREATE INDEX t_v ON t (v)");
  // A sequence-only commit lists nothing.
  db.all("SELECT nextval('s')");
  db.execute("ALTER TABLE u RENAME TO w");
  db.execute("DROP TABLE w");
  db.execute("DELETE FROM t");
  assert.deepEqual(take(log), [
    `main ${base + 1n} t`,
    `main ${base + 2n} u`,
    `main ${base + 3n} t`,
    `main ${base + 4n} t,u`,
    `main ${base + 5n} - schema`,
    `main ${base + 6n} -`,
    `main ${base + 7n} u,w schema`,
    `main ${base + 8n} w schema`,
    `main ${base + 9n} t`,
  ]);
  assert.equal(db.dataVersion("main"), base + 9n);
});

// §2.1 lists a truncated table only when it held rows, one CASCADE added included, and never as a
// schema change.
test("TRUNCATE reports the tables that held rows", () => {
  const db = memDb();
  db.execute("CREATE TABLE t (id i64 PRIMARY KEY, v i64 UNIQUE)");
  db.execute("CREATE TABLE u (id serial PRIMARY KEY, t_id i64 REFERENCES t)");
  db.execute("CREATE TABLE empty (id i64 PRIMARY KEY, t_id i64 REFERENCES t)");
  db.execute("INSERT INTO t VALUES (1, 1), (2, 2)");
  db.execute("INSERT INTO u (t_id) VALUES (1)");
  const base = db.dataVersion("main");
  const log = record(db);

  db.execute("TRUNCATE t CASCADE");
  // Truncating empty tables is an unchanged commit.
  db.execute("TRUNCATE t, u, empty");
  db.execute("INSERT INTO u (t_id) VALUES (NULL)");
  db.execute("TRUNCATE u RESTART IDENTITY");
  assert.deepEqual(take(log), [
    `main ${base + 1n} t,u`,
    `main ${base + 2n} u`,
    `main ${base + 3n} u`,
  ]);
});

test("sequence DDL changes the schema and its counter does not", () => {
  const db = memDb();
  const base = db.dataVersion("main");
  const log = record(db);
  db.execute("CREATE SEQUENCE s");
  db.all("SELECT nextval('s')");
  db.all("SELECT setval('s', 10)");
  db.execute("ALTER SEQUENCE s RESTART");
  db.execute("ALTER SEQUENCE s INCREMENT BY 2");
  db.execute("ALTER SEQUENCE s RENAME TO s2");
  db.execute("DROP SEQUENCE s2");
  assert.deepEqual(take(log), [
    `main ${base + 1n} - schema`,
    `main ${base + 2n} -`,
    `main ${base + 3n} -`,
    `main ${base + 4n} -`,
    `main ${base + 5n} - schema`,
    `main ${base + 6n} - schema`,
    `main ${base + 7n} - schema`,
  ]);
});

test("a block reports once and a rollback not at all", () => {
  const db = memDb();
  db.execute("CREATE TABLE b (id i64 PRIMARY KEY)");
  db.execute("CREATE TABLE a (id i64 PRIMARY KEY)");
  const base = db.dataVersion("main");
  const log = record(db);
  const s = db.session();
  try {
    s.begin(true);
    s.execute("INSERT INTO b VALUES (1)");
    s.execute("INSERT INTO a VALUES (1)");
    s.execute("CREATE TABLE c (id i64 PRIMARY KEY)");
    // Nothing is delivered while the block is open.
    assert.deepEqual(take(log), []);
    s.commit();
    assert.deepEqual(take(log), [`main ${base + 1n} a,b,c schema`]);

    s.begin(true);
    s.execute("INSERT INTO a VALUES (2)");
    s.rollback();
    // A writable CTE and an empty block.
    s.execute("WITH x AS (INSERT INTO a VALUES (3) RETURNING id) INSERT INTO b SELECT id FROM x");
    s.begin(true);
    s.commit();
  } finally {
    s.close();
  }
  assert.deepEqual(take(log), [`main ${base + 2n} a,b`]);
  assert.equal(db.dataVersion("main"), base + 2n);
});

test("main and an attachment commit together", () => {
  const db = memDb();
  db.attach("aux", attachMemory(), false);
  db.execute("CREATE TABLE t (id i64 PRIMARY KEY)");
  db.execute("CREATE TABLE aux.x (id i64 PRIMARY KEY)");
  const main = db.dataVersion("main");
  const aux = db.dataVersion("aux");
  const log = record(db);
  db.update((tx) => {
    tx.execute("INSERT INTO aux.x VALUES (1)");
    tx.execute("INSERT INTO t VALUES (1)");
  });
  db.execute("INSERT INTO aux.x VALUES (2)");
  assert.deepEqual(take(log), [`main ${main + 1n} t`, `aux ${aux + 1n} x`, `aux ${aux + 2n} x`]);
  assert.equal(db.dataVersion("aux"), aux + 2n);
  assert.equal(
    code(() => db.dataVersion("temp")),
    "42704",
  );
  assert.equal(
    code(() => db.dataVersion("nope")),
    "42704",
  );
  db.detach("aux");
  assert.equal(
    code(() => db.dataVersion("aux")),
    "42704",
  );
});

test("a hook may commit and its events follow", () => {
  const db = memDb();
  db.execute("CREATE TABLE t (id i64 PRIMARY KEY)");
  db.execute("CREATE TABLE audit (n i64)");
  const base = db.dataVersion("main");
  const log: string[] = [];
  db.setCommitHook((e) => {
    log.push(render(e));
    if (e.tables !== null && e.tables.length === 1 && e.tables[0] === "t") {
      db.execute("INSERT INTO audit VALUES (1)");
      // Delivered after this hook returns, not inside it.
      assert.equal(log.length, 1);
    }
  });
  db.execute("INSERT INTO t VALUES (1)");
  assert.deepEqual(take(log), [`main ${base + 1n} t`, `main ${base + 2n} audit`]);
});

test("replacing and removing the hook", () => {
  const db = memDb();
  db.execute("CREATE TABLE t (id i64 PRIMARY KEY)");
  const first = record(db);
  db.execute("INSERT INTO t VALUES (1)");
  const second = record(db);
  db.execute("INSERT INTO t VALUES (2)");
  db.setCommitHook(null);
  db.execute("INSERT INTO t VALUES (3)");
  // Each hook saw only the commits made while it was installed.
  assert.equal(take(first).length, 1);
  assert.equal(take(second).length, 1);
});

test("a throwing hook propagates and leaves later events queued", () => {
  const db = memDb();
  db.attach("aux", attachMemory(), false);
  db.execute("CREATE TABLE t (id i64 PRIMARY KEY)");
  db.execute("CREATE TABLE aux.x (id i64 PRIMARY KEY)");
  const main = db.dataVersion("main");
  const aux = db.dataVersion("aux");
  const log: string[] = [];
  let fail = true;
  db.setCommitHook((e) => {
    if (fail) {
      fail = false;
      throw new Error("hook failed");
    }
    log.push(render(e));
  });
  assert.throws(
    () =>
      db.update((tx) => {
        tx.execute("INSERT INTO t VALUES (1)");
        tx.execute("INSERT INTO aux.x VALUES (1)");
      }),
    /hook failed/,
  );
  // The commit stands; the event after the failed one is delivered at the next delivery point.
  assert.equal(db.dataVersion("main"), main + 1n);
  assert.deepEqual(take(log), [`aux ${aux + 1n} x`]);
});

test("compaction is not reported", () => {
  const dir = mkdtempSync(join(tmpdir(), "jed-notify-"));
  try {
    const db = createDatabase(join(dir, "compact.jed"), { pageSize: 4096, skipFsync: true });
    db.execute("CREATE TABLE t (id i64 PRIMARY KEY)");
    const base = db.dataVersion("main");
    const log = record(db);
    db.execute("INSERT INTO t VALUES (1)");
    db.compact("main");
    // The compaction advances the version but is no commit the hook hears of.
    assert.equal(db.dataVersion("main"), base + 2n);
    db.execute("INSERT INTO t VALUES (2)");
    assert.deepEqual(take(log), [`main ${base + 1n} t`, `main ${base + 3n} t`]);
    db.close();
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// A notifier with a recording hook, seeded at main 3 (the watch's unit tests mirror Rust's notify.rs).
function recordingNotifier(): { notifier: Notifier; events: CommitEvent[] } {
  const notifier = new Notifier();
  const events: CommitEvent[] = [];
  notifier.setHook((e) => events.push(e), [["main", 3n]]);
  return { notifier, events };
}

// A stale connection closed after a reconnect does not end the new connection's watch
// (spec/pageservice/README.md §3.8): a begin then still leaves main to the notices.
test("only the watching connection ends the watch", () => {
  const { notifier, events } = recordingNotifier();
  notifier.watchStarted(5n, true, 2);
  notifier.watchEndedBy(1);
  notifier.observed([["main", 6n]]);
  notifier.foreign("main", 6n, ["t"], false);
  notifier.watchEndedBy(2);
  notifier.observed([["main", 7n]]);
  notifier.deliver();
  assert.deepEqual(
    events.map((e) => [e.txid, e.tables]),
    [
      [5n, null],
      [6n, ["t"]],
      [7n, null],
    ],
  );
});

// A hook just installed starts from the watch's txid without reporting the commits before it.
test("a new watch reports no gap", () => {
  const { notifier, events } = recordingNotifier();
  notifier.watchStarted(9n, false, 1);
  notifier.foreign("main", 9n, [], false);
  notifier.foreign("main", 10n, [], true);
  notifier.deliver();
  assert.deepEqual(
    events.map((e) => e.txid),
    [10n],
  );
});
