// Tests for the jed-migrate TS package, driven through the public API against the shared
// ../../testdata/ corpus (design.md §10). Runs on bare Node via type-stripping: `node --test`.

import assert from "node:assert/strict";
import { rmSync } from "node:fs";
import { join } from "node:path";
import { test } from "node:test";
import { createMemoryDatabase, type Database } from "../../../impl/ts/src/lib.ts";
import {
  BadVersionError,
  IrreversibleMigrationError,
  LoadError,
  loadMigrations,
  loadMigrationsFromEntries,
  type Migration,
  MigrationError,
  Migrator,
  newMigration,
  type Options,
  resolveTargets,
} from "../src/index.ts";

const TESTDATA = join(import.meta.dirname, "../../testdata");
const testdata = (sub: string): string => join(TESTDATA, sub);

function memDb(): Database {
  return createMemoryDatabase();
}

function count(db: Database, sql: string): number {
  const row = db.get(sql);
  if (row === undefined) throw new Error("no row");
  return Number(Object.values(row)[0]);
}

// tableNames lists the database's user tables via SQL — the jed_ catalog relations are the
// introspection surface (introspection.md §6); a host reads the schema through them, there is no
// host-API convenience. ORDER BY name (byte order == the old lowercased order for these lowercase
// names).
function tableNames(db: Database): string[] {
  return db
    .all("SELECT name FROM jed_tables ORDER BY name")
    .map((row) => String(Object.values(row)[0]));
}

// ───────────────────────────── loading ─────────────────────────────

test("loads the blog set", () => {
  const migrations = loadMigrations(testdata("blog"));
  assert.equal(migrations.length, 3);
  assert.deepEqual(
    migrations.map((m) => m.name),
    ["001_create_users", "002_add_posts", "003_add_email_index"],
  );
  migrations.forEach((m, i) => {
    assert.equal(m.sequence, i + 1);
    assert.notEqual(m.down, null, `${m.name} should be reversible`);
  });
  assert.ok(migrations[0].up.includes("insert into users"));
  assert.ok(!(migrations[0].down as string).includes("insert into"));
});

test("loads the irreversible set", () => {
  const migrations = loadMigrations(testdata("irreversible"));
  assert.equal(migrations.length, 2);
  assert.notEqual(migrations[0].down, null);
  assert.equal(migrations[1].down, null); // 002 has no separator
});

test("ignores non-migration files", () => {
  const migrations = loadMigrations(testdata("ignored"));
  assert.equal(migrations.length, 1);
  assert.equal(migrations[0].name, "001_only");
});

test("refuses malformed sets", () => {
  for (const sub of ["gap", "duplicate", "missing_one", "empty_up"]) {
    assert.throws(() => loadMigrations(testdata(`malformed/${sub}`)), LoadError, sub);
  }
});

test("embedded source loads identically to the directory", () => {
  const fromDir = loadMigrations(testdata("blog"));
  // A record keyed by full path — the shape of a bundler glob; basenames are matched.
  const embedded = loadMigrationsFromEntries({
    "migrations/001_create_users.sql":
      fromDir[0].up + "\n\n---- create above / drop below ----\n\n" + fromDir[0].down,
    "migrations/002_add_posts.sql":
      fromDir[1].up + "\n\n---- create above / drop below ----\n\n" + fromDir[1].down,
    "migrations/003_add_email_index.sql":
      fromDir[2].up + "\n\n---- create above / drop below ----\n\n" + fromDir[2].down,
    "migrations/README.md": "ignored",
  });
  assert.equal(embedded.length, 3);
  assert.deepEqual(
    embedded.map((m) => m.name),
    ["001_create_users", "002_add_posts", "003_add_email_index"],
  );
});

// ───────────────────────────── the migrate walk ─────────────────────────────

test("migrate up then down round-trips", () => {
  const db = memDb();
  const m = new Migrator(db, loadMigrations(testdata("blog")));
  try {
    assert.equal(m.currentVersion(), 0);
    assert.deepEqual(tableNames(db), ["schema_version"]);

    m.migrate();
    assert.equal(m.currentVersion(), 3);
    assert.deepEqual(tableNames(db), ["posts", "schema_version", "users"]);

    m.migrateTo(0);
    assert.equal(m.currentVersion(), 0);
    assert.deepEqual(tableNames(db), ["schema_version"]);

    // Back up again — proves the down halves truly reversed the schema.
    m.migrate();
    assert.deepEqual(tableNames(db), ["posts", "schema_version", "users"]);
  } finally {
    m.close();
  }
});

test("stepwise migration runs the multi-statement up half", () => {
  const db = memDb();
  const m = new Migrator(db, loadMigrations(testdata("blog")));
  try {
    for (let target = 1; target <= 3; target++) {
      m.migrateTo(target);
      assert.equal(m.currentVersion(), target);
    }
    assert.equal(count(db, "select count(*) as n from users"), 2);
  } finally {
    m.close();
  }
});

test("fast path is a no-op", () => {
  const db = memDb();
  const m = new Migrator(db, loadMigrations(testdata("blog")));
  try {
    m.migrate();
    m.migrateTo(3);
    m.migrate();
    assert.equal(m.currentVersion(), 3);
  } finally {
    m.close();
  }
});

test("a bad target is rejected", () => {
  const db = memDb();
  const m = new Migrator(db, loadMigrations(testdata("blog")));
  try {
    assert.throws(() => m.migrateTo(4), BadVersionError);
    assert.throws(() => m.migrateTo(-1), BadVersionError);
  } finally {
    m.close();
  }
});

test("an irreversible down fails and leaves the version unmoved", () => {
  const db = memDb();
  const m = new Migrator(db, loadMigrations(testdata("irreversible")));
  try {
    m.migrate();
    assert.equal(m.currentVersion(), 2);
    assert.throws(() => m.migrateTo(0), IrreversibleMigrationError);
    assert.equal(m.currentVersion(), 2);
  } finally {
    m.close();
  }
});

test("a migration error carries context and rolls back", () => {
  const db = memDb();
  const migrations: Migration[] = [
    {
      sequence: 1,
      name: "001_bad",
      up: "create table ok (id bigint primary key);\ninsert into nope (id) values (1);",
      down: null,
    },
  ];
  const m = new Migrator(db, migrations);
  try {
    let caught: unknown;
    try {
      m.migrate();
    } catch (e) {
      caught = e;
    }
    assert.ok(caught instanceof MigrationError, `expected MigrationError, got ${caught}`);
    assert.equal((caught as MigrationError).migration, "001_bad");
    assert.equal((caught as MigrationError).direction, "up");
    assert.notEqual((caught as MigrationError).statement, "");
    assert.equal((caught as MigrationError).sqlState(), "42P01"); // undefined table
    assert.equal(m.currentVersion(), 0); // rolled back
    assert.ok(!tableNames(db).includes("ok"));
  } finally {
    m.close();
  }
});

test("in-script transaction control is rejected", () => {
  const db = memDb();
  const m = new Migrator(db, loadMigrations(testdata("tx_control")));
  try {
    let caught: unknown;
    try {
      m.migrate();
    } catch (e) {
      caught = e;
    }
    assert.ok(caught instanceof MigrationError);
    assert.equal((caught as MigrationError).sqlState(), "0A000");
    assert.equal(m.currentVersion(), 0);
  } finally {
    m.close();
  }
});

test("status reports progress", () => {
  const db = memDb();
  const m = new Migrator(db, loadMigrations(testdata("blog")));
  try {
    assert.deepEqual(m.status(), { current: 0, target: 3, pending: 3 });
    m.migrateTo(2);
    assert.deepEqual(m.status(), { current: 2, target: 3, pending: 1 });
  } finally {
    m.close();
  }
});

test("setVersion adopts an existing database", () => {
  const db = memDb();
  const m = new Migrator(db, loadMigrations(testdata("blog")));
  try {
    // The database already has migration 001's schema, built outside the migrator.
    db.executeScript(m.migrations[0].up);
    // Baseline at 1: records the version and runs nothing.
    m.setVersion(1);
    assert.equal(m.currentVersion(), 1);
    assert.deepEqual(tableNames(db), ["schema_version", "users"]);
    // Migrating from the baseline applies only 002 and 003.
    m.migrate();
    assert.deepEqual(tableNames(db), ["posts", "schema_version", "users"]);
    // Setting the version back to 0 runs no down migration either.
    m.setVersion(0);
    assert.equal(m.currentVersion(), 0);
    assert.deepEqual(tableNames(db), ["posts", "schema_version", "users"]);
  } finally {
    m.close();
  }
});

test("setVersion range-checks and repairs", () => {
  const db = memDb();
  const m = new Migrator(db, loadMigrations(testdata("blog")));
  try {
    for (const v of [4, -1, 1.5]) {
      assert.throws(
        () => m.setVersion(v),
        (e: unknown) => e instanceof BadVersionError && e.whence === "target",
      );
    }
    assert.equal(m.currentVersion(), 0);
    // A version table outside 0 … N blocks migrateTo but not setVersion, which repairs it.
    db.executeScript("update schema_version set version = 99");
    assert.throws(
      () => m.migrate(),
      (e: unknown) => e instanceof BadVersionError && e.whence === "database",
    );
    m.setVersion(3);
    assert.deepEqual(m.status(), { current: 3, target: 3, pending: 0 });
  } finally {
    m.close();
  }
});

// recordingOptions returns Options whose onStart records every call into the returned log as
// [sequence, name, direction, sql].
function recordingOptions(): { opts: Options; events: [number, string, string, string][] } {
  const events: [number, string, string, string][] = [];
  const opts: Options = {
    onStart: (sequence, name, direction, sql) => {
      events.push([sequence, name, direction, sql]);
    },
  };
  return { opts, events };
}

test("onStart reports each step", () => {
  const db = memDb();
  const { opts, events } = recordingOptions();
  const m = new Migrator(db, loadMigrations(testdata("blog")), opts);
  try {
    const mg = m.migrations;
    // Up 0 → 3: one call per step, in order, each with that migration's up half.
    m.migrate();
    assert.deepEqual(events, [
      [1, mg[0].name, "up", mg[0].up],
      [2, mg[1].name, "up", mg[1].up],
      [3, mg[2].name, "up", mg[2].up],
    ]);
    // The already-at-target fast path and a refused target run no step, so no call.
    events.length = 0;
    m.migrate();
    assert.throws(() => m.migrateTo(4), BadVersionError);
    m.setVersion(3);
    assert.deepEqual(events, []);
    // Down 3 → 1: each step reports the migration being reversed (its own sequence) and its
    // down half.
    m.migrateTo(1);
    assert.deepEqual(events, [
      [3, mg[2].name, "down", mg[2].down],
      [2, mg[1].name, "down", mg[1].down],
    ]);
  } finally {
    m.close();
  }
});

test("onStart skips a refused irreversible step and precedes a failure", () => {
  const { opts, events } = recordingOptions();
  const m = new Migrator(memDb(), loadMigrations(testdata("irreversible")), opts);
  try {
    m.migrate();
    // The down through the irreversible 002 is refused before the step starts: no call.
    events.length = 0;
    assert.throws(() => m.migrateTo(0), IrreversibleMigrationError);
    assert.deepEqual(events, []);
  } finally {
    m.close();
  }
  // A step that then fails was already reported.
  const up = "insert into nope (id) values (1);";
  const bad = new Migrator(memDb(), [{ sequence: 1, name: "001_bad", up, down: null }], opts);
  try {
    assert.throws(() => bad.migrate(), MigrationError);
    assert.deepEqual(events, [[1, "001_bad", "up", up]]);
  } finally {
    bad.close();
  }
});

test("a throwing onStart aborts before the step's transaction opens", () => {
  const db = memDb();
  const boom = new Error("boom");
  const m = new Migrator(db, loadMigrations(testdata("blog")), {
    onStart: (sequence) => {
      if (sequence === 2) throw boom;
    },
  });
  try {
    assert.throws(
      () => m.migrate(),
      (e: unknown) => e === boom,
    );
    // Step 1 committed; step 2 never began, so no transaction is left open and the migrator
    // keeps working.
    assert.equal(m.currentVersion(), 1);
    m.migrateTo(0);
    assert.equal(m.currentVersion(), 0);
  } finally {
    m.close();
  }
});

// ───────────────────────────── single-transaction mode ─────────────────────────────

test("singleTransaction round-trips", () => {
  const db = memDb();
  const { opts, events } = recordingOptions();
  const m = new Migrator(db, loadMigrations(testdata("blog")), {
    ...opts,
    singleTransaction: true,
  });
  try {
    const mg = m.migrations;
    // Up 0 → 3 in one transaction: onStart still fires once per step, in walk order.
    m.migrate();
    assert.equal(m.currentVersion(), 3);
    assert.deepEqual(tableNames(db), ["posts", "schema_version", "users"]);
    assert.deepEqual(events, [
      [1, mg[0].name, "up", mg[0].up],
      [2, mg[1].name, "up", mg[1].up],
      [3, mg[2].name, "up", mg[2].up],
    ]);
    // The fast path runs nothing.
    events.length = 0;
    m.migrate();
    assert.deepEqual(events, []);
    // Down 3 → 0 in one transaction: each step reports the migration it reverses.
    m.migrateTo(0);
    assert.equal(m.currentVersion(), 0);
    assert.deepEqual(tableNames(db), ["schema_version"]);
    assert.deepEqual(events, [
      [3, mg[2].name, "down", mg[2].down],
      [2, mg[1].name, "down", mg[1].down],
      [1, mg[0].name, "down", mg[0].down],
    ]);
  } finally {
    m.close();
  }
});

test("singleTransaction rolls back the whole run on a failure", () => {
  const migrations = loadMigrations(testdata("all_or_nothing"));
  // Per step, the failing 003 leaves the database at 2.
  const perStep = new Migrator(memDb(), migrations);
  try {
    assert.throws(() => perStep.migrate(), MigrationError);
    assert.equal(perStep.currentVersion(), 2);
  } finally {
    perStep.close();
  }
  // In one transaction, the same failure leaves the database at 0, with neither table.
  const db = memDb();
  const { opts, events } = recordingOptions();
  const m = new Migrator(db, migrations, { ...opts, singleTransaction: true });
  try {
    let caught: unknown;
    try {
      m.migrate();
    } catch (e) {
      caught = e;
    }
    assert.ok(caught instanceof MigrationError, `expected MigrationError, got ${caught}`);
    assert.equal(caught.migration, "003_fill_parts");
    assert.equal(caught.direction, "up");
    assert.equal(caught.sqlState(), "42P01");
    assert.equal(m.currentVersion(), 0); // the whole run rolled back
    assert.deepEqual(tableNames(db), ["schema_version"]);
    // Every step that ran was reported; the last names the one that failed.
    assert.deepEqual(
      events.map((e) => e[1]),
      ["001_create_gadgets", "002_create_parts", "003_fill_parts"],
    );
    // No transaction is left open: the migrator keeps working.
    m.migrateTo(2);
    assert.equal(m.currentVersion(), 2);
  } finally {
    m.close();
  }
});

test("singleTransaction refuses an irreversible down up front", () => {
  const migrations = loadMigrations(testdata("all_or_nothing"));
  // Per step, the down walk 2 → 0 commits 002's down, then refuses 001.
  const perStep = new Migrator(memDb(), migrations);
  try {
    perStep.migrateTo(2);
    assert.throws(
      () => perStep.migrateTo(0),
      (e: unknown) => e instanceof IrreversibleMigrationError && e.sequence === 1,
    );
    assert.equal(perStep.currentVersion(), 1);
  } finally {
    perStep.close();
  }
  // In one transaction it is refused before anything runs: no step, no onStart call.
  const db = memDb();
  const { opts, events } = recordingOptions();
  const m = new Migrator(db, migrations, { ...opts, singleTransaction: true });
  try {
    m.migrateTo(2);
    events.length = 0;
    assert.throws(
      () => m.migrateTo(0),
      (e: unknown) =>
        e instanceof IrreversibleMigrationError &&
        e.sequence === 1 &&
        e.migration === "001_create_gadgets",
    );
    assert.deepEqual(events, []);
    assert.equal(m.currentVersion(), 2); // unmoved
    assert.deepEqual(tableNames(db), ["gadgets", "parts", "schema_version"]);
    // A down walk that stops above the irreversible migration still runs.
    m.migrateTo(1);
  } finally {
    m.close();
  }
});

test("singleTransaction rolls back the whole run when onStart throws", () => {
  const db = memDb();
  const boom = new Error("boom");
  const m = new Migrator(db, loadMigrations(testdata("blog")), {
    singleTransaction: true,
    onStart: (sequence) => {
      if (sequence === 2) throw boom;
    },
  });
  try {
    assert.throws(
      () => m.migrate(),
      (e: unknown) => e === boom,
    );
    // Step 1 ran inside the run's transaction, so it rolled back with it.
    assert.equal(m.currentVersion(), 0);
    assert.deepEqual(tableNames(db), ["schema_version"]);
    // No transaction is left open: a run that stops short of step 2 commits.
    m.migrateTo(1);
    assert.equal(m.currentVersion(), 1);
  } finally {
    m.close();
  }
});

test("custom version table", () => {
  const db = memDb();
  const m = new Migrator(db, loadMigrations(testdata("blog")), { versionTable: "migration_state" });
  try {
    m.migrateTo(1);
    const names = tableNames(db);
    assert.ok(names.includes("migration_state"));
    assert.ok(!names.includes("schema_version"));
  } finally {
    m.close();
  }
});

test("an invalid version table name is rejected", () => {
  const db = memDb();
  assert.throws(
    () =>
      new Migrator(db, loadMigrations(testdata("blog")), {
        versionTable: "bad name; drop table x",
      }),
    LoadError,
  );
});

// ───────────────────────────── target grammar ─────────────────────────────

test("resolves the target grammar", () => {
  const N = 5;
  assert.deepEqual(resolveTargets("", 0, N), [5]);
  assert.deepEqual(resolveTargets("last", 2, N), [5]);
  assert.deepEqual(resolveTargets("3", 0, N), [3]);
  assert.deepEqual(resolveTargets("0", 5, N), [0]);
  assert.deepEqual(resolveTargets("+2", 1, N), [3]);
  assert.deepEqual(resolveTargets("-2", 5, N), [3]);
  assert.deepEqual(resolveTargets("-+1", 5, N), [4, 5]);
  assert.deepEqual(resolveTargets("-+3", 5, N), [2, 5]);
  for (const bad of ["6", "+9", "-+9", "banana", "+"]) {
    assert.throws(() => resolveTargets(bad, 5, N), bad);
  }
  assert.throws(() => resolveTargets("-1", 0, N));
});

// ───────────────────────────── scaffolding ─────────────────────────────

test("newMigration scaffolds the next sequence", () => {
  const dir = join(import.meta.dirname, `../.tmp-new-${process.pid}`);
  rmSync(dir, { recursive: true, force: true });
  try {
    const p1 = newMigration(dir, "create_users");
    assert.ok(p1.endsWith("001_create_users.sql"));
    const p2 = newMigration(dir, "add_posts");
    assert.ok(p2.endsWith("002_add_posts.sql"));
    // The comment-only stubs have empty up halves, so loading refuses the set.
    assert.throws(() => loadMigrations(dir), LoadError);
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});
