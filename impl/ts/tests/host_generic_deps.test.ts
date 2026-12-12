// Generic host functions in persisted expressions (spec/design/builtin-registration.md §7 step 7b,
// format v85): the parts the corpus cannot reach (CLAUDE.md §7) — a file reopened under another
// registry, where a dependency names a generic function's slots by spelling: the same registration
// matches; another version, another component, or the same name with other slots is stale (XX002 on
// a write, the index skipped by reads); a missing one is 42883 on a write. The SQL behavior is
// spec/conformance/suites/types/host_persisted_generic_jed.test. Mirrors
// impl/go/host_generic_deps_test.go.

import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";
import {
  createDatabase,
  type Database,
  EngineError,
  Environment,
  openDatabase,
} from "../src/lib.ts";
import type { HostFunctionSpec } from "../src/lib.ts";
import { intValue, nullValue, type Value } from "../src/value.ts";
import { queryOutcome } from "./util.ts";

const GEN_COMPONENT = "com.example/gen";

function asInt(v: Value): bigint {
  if (v.kind !== "int") throw new Error("expected int arg");
  return v.int;
}

function firstElem(args: Value[]): Value {
  const a = args[0]!;
  return a.kind === "array" && a.elements.length > 0 ? a.elements[0]! : nullValue();
}

// genHash is gen_hash(family:integer) → same_as_input, n * 10, at component and version.
function genHash(component: string, version: number): HostFunctionSpec {
  return {
    name: "gen_hash",
    argTypes: ["family:integer"],
    result: "same_as_input",
    kernel: (_ctx, args) => intValue(asInt(args[0]!) * 10n),
    volatility: "immutable",
    componentId: component,
    semanticVersion: version,
  };
}

// genHashExact is gen_hash(i64) → i64 under the same identity as genHash: the same name with a
// concrete signature, which a call over an i64 column resolves to instead.
function genHashExact(component: string, version: number): HostFunctionSpec {
  return { ...genHash(component, version), argTypes: ["i64"], result: "i64" };
}

// genFirst is gen_first(anyarray) → anyelement, the first element (NULL for an empty array).
function genFirst(component: string, version: number): HostFunctionSpec {
  return {
    name: "gen_first",
    argTypes: ["anyarray"],
    result: "anyelement",
    kernel: (_ctx, args) => firstElem(args),
    volatility: "immutable",
    componentId: component,
    semanticVersion: version,
  };
}

function envWith(...specs: HostFunctionSpec[]): Environment {
  const b = Environment.builder();
  for (const s of specs) b.registerFunction(s);
  return b.build();
}

// genEnv registers gen_hash and gen_first at version.
function genEnv(version: number): Environment {
  return envWith(genHash(GEN_COMPONENT, version), genFirst(GEN_COMPONENT, version));
}

function codeOf(q: Database, sql: string): string | null {
  try {
    queryOutcome(q, sql);
    return null;
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    throw e;
  }
}

function wantCode(q: Database, sql: string, code: string): void {
  assert.equal(codeOf(q, sql), code, sql);
}

function wantOK(q: Database, sql: string): void {
  queryOutcome(q, sql);
}

function ints(q: Database, sql: string): bigint[] {
  const o = queryOutcome(q, sql);
  if (o.kind !== "query") throw new Error(`expected a query result for ${sql}`);
  return o.rows.map((r) => asInt(r[0]!));
}

const scratch = mkdtempSync(join(tmpdir(), "jed-generic-deps-"));
after(() => rmSync(scratch, { recursive: true, force: true }));

function openFile(path: string, env: Environment): Database {
  return openDatabase(path, { skipFsync: true, environment: env });
}

// createGenericFile writes a file whose table t has an index over each generic function, a CHECK, a
// stored generated column over gen_hash, and a column of a domain whose check calls gen_first: rows 1
// and 2, and filler rows 100 … 399.
function createGenericFile(name: string): string {
  const path = join(scratch, name);
  const db = createDatabase(path, { skipFsync: true, environment: genEnv(1) });
  for (const s of [
    "CREATE DOMAIN firsts AS i64[] CONSTRAINT firsts_check CHECK (gen_first(VALUE) > 0)",
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64, xs i64[], g i64 GENERATED ALWAYS AS (gen_hash(a)) STORED, " +
      "f firsts, CONSTRAINT t_small CHECK (gen_hash(a) < 100000))",
    "CREATE INDEX t_hash ON t (gen_hash(a))",
    "CREATE INDEX t_first ON t (gen_first(xs))",
    "INSERT INTO t (id, a, xs, f) VALUES (1, 3, '{7,8}', '{1}'), (2, 5, '{9}', '{2}')",
    // Filler rows, so the indexes span more than one leaf.
    "INSERT INTO t (id, a, xs, f) SELECT i, i, ARRAY[i], ARRAY[1] FROM generate_series(100, 399) AS s(i)",
  ])
    db.execute(s);
  db.close();
  return path;
}

test("generic dependencies reopen with a matching registry", () => {
  const db = openFile(createGenericFile("generic_match.jed"), genEnv(1));
  try {
    // The dependencies match the registration by its slots, so writes maintain the indexes and
    // compute the column and checks.
    wantOK(db, "INSERT INTO t (id, a, xs, f) VALUES (3, 3, '{4}', '{5}')");
    wantCode(db, "INSERT INTO t (id, a, xs, f) VALUES (4, 3, '{4}', '{0}')", "23514");
    wantCode(db, "INSERT INTO t (id, a, xs, f) VALUES (4, 10000, '{4}', '{1}')", "23514");
    assert.deepEqual(ints(db, "SELECT id FROM t WHERE gen_hash(a) = 30 ORDER BY id"), [1n, 3n]);
    assert.deepEqual(ints(db, "SELECT id FROM t WHERE gen_first(xs) = 9"), [2n]);
    assert.deepEqual(ints(db, "SELECT g FROM t WHERE id < 100 ORDER BY id"), [30n, 50n, 30n]);
    // A retype keeps the stored values: the recorded generic dependency resolves, so it proceeds.
    wantOK(db, "ALTER TABLE t ALTER COLUMN g TYPE decimal");
    const r = db.integrityCheck("main", { level: "full", constraints: true });
    assert.deepEqual([r.findings, r.skipped], [[], []]);
  } finally {
    db.close();
  }
});

test("adding an exact overload preserves stored generic calls across reopen", () => {
  const env = envWith(
    { ...genHashExact(GEN_COMPONENT, 1), kernel: () => intValue(-1n) },
    genHash(GEN_COMPONENT, 1),
    genFirst(GEN_COMPONENT, 1),
  );
  const db = openFile(createGenericFile("generic_extra.jed"), env);
  try {
    assert.deepEqual(ints(db, "SELECT gen_hash(a) FROM t WHERE id = 1"), [-1n]);
    assert.deepEqual(ints(db, "SELECT id FROM t WHERE gen_hash(a) = 30"), []);
    wantOK(db, "INSERT INTO t (id, a) VALUES (3, 7)");
    assert.deepEqual(ints(db, "SELECT g FROM t WHERE id = 3"), [70n]);
    wantCode(db, "INSERT INTO t (id, a) VALUES (4, 10000)", "23514");
    const r = db.integrityCheck("main", { level: "full", constraints: true });
    assert.deepEqual([r.findings, r.skipped], [[], []]);
  } finally {
    db.close();
  }
});

for (const [name, env] of [
  ["version", () => genEnv(2)],
  ["component", () => envWith(genHash("org.other/gen", 1), genFirst("org.other/gen", 1))],
  // The same name, component and version with other slots is another function: a call over an i64
  // now resolves to the concrete gen_hash(i64), which the family:integer dependency does not name;
  // gen_first(anyarray) is gen_first(i64[]).
  [
    "slots",
    () =>
      envWith(genHashExact(GEN_COMPONENT, 1), {
        ...genFirst(GEN_COMPONENT, 1),
        argTypes: ["i64[]"],
        result: "i64",
      }),
  ],
] as const) {
  test(`generic dependencies reopen with a different ${name}`, () => {
    const db = openFile(createGenericFile(`generic_stale_${name}.jed`), env());
    try {
      // Reads never resolve the stale dependencies.
      assert.deepEqual(ints(db, "SELECT id FROM t WHERE gen_first(xs) = 9"), [2n]);
      // Every write maintaining a stale index, generated column, CHECK or domain check is refused
      // before it mutates anything.
      wantCode(db, "INSERT INTO t (id, a, xs) VALUES (3, 1, '{1}')", "XX002");
      wantCode(db, "UPDATE t SET a = 4 WHERE id = 1", "XX002");
      wantCode(db, "SELECT '{1}'::firsts", "XX002");
      assert.deepEqual(ints(db, "SELECT a FROM t WHERE id < 100 ORDER BY id"), [3n, 5n]);
      wantCode(db, "ALTER TABLE t ALTER COLUMN g TYPE decimal", "XX002");
      if (name === "slots") wantCode(db, "REINDEX INDEX t_hash", "XX002");
      // A DELETE maintains the indexes, so it is refused too (the index rule).
      wantCode(db, "DELETE FROM t WHERE id = 1", "XX002");
    } finally {
      db.close();
    }
  });
}

test("generic dependencies reopen with the functions missing", () => {
  const db = openFile(createGenericFile("generic_missing.jed"), new Environment());
  try {
    assert.deepEqual(ints(db, "SELECT g FROM t WHERE id < 100 ORDER BY id"), [30n, 50n]);
    wantCode(db, "INSERT INTO t (id, a, xs) VALUES (3, 1, '{1}')", "42883");
    const r = db.integrityCheck("main", { level: "full", constraints: true });
    for (const object of ["t_hash", "t_first"]) {
      assert.ok(
        r.skipped.some((s) => s.object === object && s.reason === "missing_host_function"),
        `integrity skipped ${JSON.stringify(r.skipped)}, want ${object} missing_host_function`,
      );
    }
    wantCode(db, "DELETE FROM t WHERE id = 1", "42883");
  } finally {
    db.close();
  }
});

// REINDEX and the rebuilds re-record the current registration's slots, after which it is the current
// one and the old one stale.
test("generic dependencies are re-recorded by the rebuilds", () => {
  const path = createGenericFile("generic_rebuild.jed");
  let db = openFile(path, genEnv(2));
  wantOK(db, "REINDEX TABLE t");
  wantOK(db, "ALTER TABLE t ALTER COLUMN g SET EXPRESSION AS (gen_hash(a))");
  wantOK(db, "ALTER TABLE t DROP CONSTRAINT t_small");
  wantOK(db, "ALTER TABLE t ADD CONSTRAINT t_small CHECK (gen_hash(a) < 100000)");
  wantOK(db, "BEGIN");
  wantOK(db, "ALTER DOMAIN firsts DROP CONSTRAINT firsts_check");
  wantOK(db, "ALTER DOMAIN firsts ADD CONSTRAINT firsts_check CHECK (gen_first(VALUE) > 0)");
  wantOK(db, "COMMIT");
  wantOK(db, "INSERT INTO t (id, a, xs, f) VALUES (3, 1, '{1}', '{1}')");
  db.close();
  db = openFile(path, genEnv(2));
  wantOK(db, "INSERT INTO t (id, a, xs, f) VALUES (4, 1, '{1}', '{1}')");
  db.close();
  db = openFile(path, genEnv(1));
  try {
    wantCode(db, "INSERT INTO t (id, a, xs) VALUES (5, 1, '{1}')", "XX002");
  } finally {
    db.close();
  }
});
