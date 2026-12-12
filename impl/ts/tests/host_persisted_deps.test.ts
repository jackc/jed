// Host functions in stored generated columns and domain checks (spec/design/builtin-registration.md
// §7 step 7a, format v84): the parts the corpus cannot reach (CLAUDE.md §7) — admission without a
// component identity, and a file reopened under another registry (the function missing, or at
// another component or version), the rebuilds and integrityCheck's skip. The SQL behavior is
// spec/conformance/suites/types/host_persisted_deps_jed.test. Mirrors
// impl/go/host_persisted_deps_test.go.

import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";
import {
  createDatabase,
  createMemoryDatabase,
  type Database,
  EngineError,
  Environment,
  hostValue,
  openDatabase,
} from "../src/lib.ts";
import type { HostFunctionSpec } from "../src/lib.ts";
import type { Session } from "../src/shared.ts";
import { boolValue, intValue, type Value } from "../src/value.ts";
import { queryOutcome } from "./util.ts";

function asInt(v: Value): bigint {
  if (v.kind !== "int") throw new Error("expected int arg");
  return v.int;
}

// geo_hash(i64) -> i64 = a * factor (or a / 10 when coarse) under a component and version; immutable
// unless volatile is set, and with no component identity when component is null.
function geo(
  component: string | null,
  version: number,
  kernel: (a: bigint) => bigint,
  volatile = false,
): HostFunctionSpec {
  return {
    name: "geo_hash",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, args) => intValue(kernel(asInt(args[0]!))),
    ...(volatile ? {} : { volatility: "immutable" as const }),
    ...(component !== null ? { componentId: component, semanticVersion: version } : {}),
  };
}
const geoHash = (component: string, version: number): HostFunctionSpec =>
  geo(component, version, (a) => a * 10n);
const geoHashCoarse = (component: string, version: number): HostFunctionSpec =>
  geo(component, version, (a) => a / 10n);

function envWith(...specs: HostFunctionSpec[]): Environment {
  const b = Environment.builder();
  for (const s of specs) b.registerFunction(s);
  return b.build();
}

function dbExt(environment: Environment, stmts: string[]): Session {
  const s = createMemoryDatabase({ environment }).session();
  for (const stmt of stmts) s.execute(stmt);
  return s;
}

function codeOf(q: Session | Database, sql: string): string | null {
  try {
    queryOutcome(q, sql);
    return null;
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    throw e;
  }
}

function wantCode(q: Session | Database, sql: string, code: string): void {
  assert.equal(codeOf(q, sql), code, sql);
}

function wantOK(q: Session | Database, sql: string): void {
  queryOutcome(q, sql);
}

function ints(q: Session | Database, sql: string): bigint[] {
  const o = queryOutcome(q, sql);
  if (o.kind !== "query") throw new Error(`expected a query result for ${sql}`);
  return o.rows.map((r) => asInt(r[0]!));
}

const scratch = mkdtempSync(join(tmpdir(), "jed-persisted-deps-"));
after(() => rmSync(scratch, { recursive: true, force: true }));

function createFile(path: string, env: Environment, stmts: string[]): void {
  const db = createDatabase(path, { skipFsync: true, environment: env });
  for (const s of stmts) db.execute(s);
  db.close();
}

function openFile(path: string, env: Environment): Database {
  return openDatabase(path, { skipFsync: true, environment: env });
}

// No column has type token. Only the persisted function signatures refer
// to it. All functions keep their component and version throughout.
function tokenEnv(
  version: number,
  { componentId = "test/token", customKey = true, rejectInput = false } = {},
): Environment {
  const utf8 = new TextEncoder();
  const text = new TextDecoder();
  const b = Environment.builder().registerType({
    name: "token",
    componentId,
    version,
    input: (s: string) => {
      if (rejectInput) throw new Error("changed token input");
      return utf8.encode(s);
    },
    output: (body: Uint8Array) => text.decode(body),
    key: customKey ? (body: Uint8Array) => utf8.encode(text.decode(body).toLowerCase()) : undefined,
  });
  b.registerFunction({
    name: "make_token",
    argTypes: ["text"],
    result: "token",
    volatility: "immutable",
    componentId: "test/make_token",
    semanticVersion: 1,
    kernel: (_, args) => {
      const v = args[0]!;
      assert.equal(v.kind, "text");
      return hostValue("token", utf8.encode(v.text));
    },
  });
  for (const [name, other] of [
    ["token_ok", "text"],
    ["token_ok_any", "anyelement"],
  ] as const) {
    b.registerFunction({
      name,
      argTypes: ["token", other],
      result: "boolean",
      volatility: "immutable",
      componentId: "test/" + name,
      semanticVersion: 1,
      kernel: () => boolValue(true),
    });
  }
  return b.build();
}

test("REINDEX refreshes a changed host result type without changing the overload", () => {
  const path = join(scratch, "token_index.jed");
  createFile(path, tokenEnv(1), [
    "CREATE TABLE t (label text)",
    "INSERT INTO t VALUES ('A')",
    "CREATE INDEX by_token ON t (make_token(label))",
  ]);
  const update = "UPDATE t SET label = 'B'";
  let db = openFile(path, tokenEnv(2));
  try {
    assert.deepEqual(ints(db, "SELECT count(*) FROM t WHERE label = 'A'"), [1n]);
    wantCode(db, update, "XX002");
    const r = db.integrityCheck("main", { level: "full" });
    assert.deepEqual(r.skipped, [{ object: "by_token", reason: "missing_host_type" }]);
    wantOK(db, "CREATE TABLE unrelated (n integer)");
  } finally {
    db.close();
  }
  db = openFile(path, tokenEnv(2));
  try {
    wantCode(db, update, "XX002");
    wantOK(db, "REINDEX INDEX by_token");
    wantOK(db, update);
    assert.deepEqual(ints(db, "SELECT count(*) FROM t WHERE make_token(label) = 'b'::token"), [1n]);
  } finally {
    db.close();
  }
  db = openFile(path, tokenEnv(2));
  try {
    wantOK(db, update);
  } finally {
    db.close();
  }
  db = openFile(path, tokenEnv(1));
  try {
    wantCode(db, update, "XX002");
  } finally {
    db.close();
  }
});

test("a changed concrete host argument makes checks and stored generation stale", () => {
  const path = join(scratch, "token_arg.jed");
  createFile(path, tokenEnv(1), [
    "CREATE TABLE t (label text CONSTRAINT token_check CHECK (token_ok('x'::token, label)))",
    "CREATE TABLE g (label text, n i64 GENERATED ALWAYS AS (CASE WHEN token_ok_any('x'::token, label) THEN 1 ELSE 0 END) STORED)",
    "CREATE DOMAIN d AS text CHECK (token_ok('x'::token, VALUE))",
    "CREATE TABLE u (label d)",
    "INSERT INTO t VALUES ('A')",
    "INSERT INTO g (label) VALUES ('A')",
  ]);
  for (const [change, environment] of [
    ["matching", tokenEnv(1)],
    ["version", tokenEnv(2)],
    ["version with incompatible input", tokenEnv(2, { rejectInput: true })],
    ["component", tokenEnv(1, { componentId: "other/token" })],
    ["key kind", tokenEnv(1, { customKey: false })],
  ] as const) {
    const db = openFile(path, environment);
    try {
      assert.deepEqual(ints(db, "SELECT n FROM g"), [1n]);
      for (const sql of ["UPDATE t SET label = 'B'", "UPDATE g SET label = 'B'", "SELECT 'B'::d"]) {
        assert.equal(codeOf(db, sql), change === "matching" ? null : "XX002", change + " " + sql);
      }
      if (change !== "matching") {
        // Retyping keeps the old stored values, so cannot refresh the implementation.
        wantCode(db, "ALTER TABLE g ALTER COLUMN n TYPE decimal", "XX002");
        const r = db.integrityCheck("main", { level: "full", constraints: true });
        assert.deepEqual(r.skipped, [
          { object: "token_check", reason: "missing_host_function" },
          { object: "u.label", reason: "missing_host_function" },
        ]);
      }
    } finally {
      db.close();
    }
  }
});

test("full row revalidation refreshes a changed host argument type", () => {
  for (const domain of [true, false]) {
    const path = join(scratch, domain ? "token_domain.jed" : "token_check.jed");
    createFile(
      path,
      tokenEnv(1),
      domain
        ? [
            "CREATE DOMAIN d AS text",
            "CREATE TABLE t (label d)",
            "INSERT INTO t VALUES ('A')",
            "ALTER DOMAIN d ADD CONSTRAINT c CHECK (token_ok('x'::token, VALUE)) NOT VALID",
          ]
        : [
            "CREATE TABLE t (label text CHECK (token_ok('x'::token, label)), n integer)",
            "INSERT INTO t VALUES ('A', 1)",
          ],
    );
    const db = openFile(path, tokenEnv(2));
    try {
      const update = "UPDATE t SET label = 'B'";
      wantCode(db, update, "XX002");
      wantOK(
        db,
        domain
          ? "ALTER DOMAIN d VALIDATE CONSTRAINT c"
          : "ALTER TABLE t ALTER COLUMN n TYPE bigint",
      );
      wantOK(db, update);
    } finally {
      db.close();
    }
  }
});

// createGeneratedFile writes a file whose stored column g is geo_hash(a) under v1 (a * 10) and whose
// domain small's check small_check is geo_hash(VALUE) < 100, holding the row (1, 3, 30, 4).
function createGeneratedFile(name: string): string {
  const path = join(scratch, name);
  createFile(path, envWith(geoHash("com.example/geo_hash", 1)), [
    "CREATE DOMAIN small AS i64 CONSTRAINT small_check CHECK (geo_hash(VALUE) < 100)",
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED, b small)",
    "INSERT INTO t (id, a, b) VALUES (1, 3, 4)",
  ]);
  return path;
}

test("host function admission in generated columns and domains", () => {
  // A stored column takes the index rule: an identity (42P17) and immutability (42P17).
  const s = dbExt(envWith(geo(null, 0, (a) => a * 10n)), [
    "CREATE TABLE u (id i64 PRIMARY KEY, a i64)",
  ]);
  wantCode(s, "CREATE TABLE t (a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED)", "42P17");
  wantCode(s, "ALTER TABLE u ADD COLUMN g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED", "42P17");
  // A domain check takes the CHECK rule (an identity), a domain default the DEFAULT rule (none).
  wantCode(s, "CREATE DOMAIN d AS i64 CHECK (geo_hash(VALUE) < 100)", "42P17");
  wantOK(s, "CREATE DOMAIN dd AS i64 DEFAULT geo_hash(5)");
  wantOK(s, "CREATE TABLE w (id i64 PRIMARY KEY, b dd)");
  wantOK(s, "INSERT INTO w (id) VALUES (1)");
  assert.deepEqual(ints(s, "SELECT b FROM w"), [50n]);
  const v = dbExt(envWith(geo("com.example/geo_hash", 1, (a) => a * 10n, true)), [
    "CREATE TABLE u (a i64)",
  ]);
  wantCode(v, "CREATE TABLE t (a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED)", "42P17");
  // A volatile but versioned function backs a domain check: no volatility gate.
  wantOK(v, "CREATE DOMAIN d AS i64 CHECK (geo_hash(VALUE) < 100)");
  wantCode(v, "SELECT 10::d", "23514");
  const i = dbExt(envWith(geoHash("com.example/geo_hash", 1)), ["CREATE TABLE u (a i64)"]);
  // A virtual column refuses a host function as PostgreSQL refuses an extension's (0A000).
  wantCode(i, "CREATE TABLE t (a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) VIRTUAL)", "0A000");
  wantOK(
    i,
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED)",
  );
  wantOK(i, "INSERT INTO t (id, a) VALUES (1, 4)");
  assert.deepEqual(ints(i, "SELECT g FROM t"), [40n]);
});

test("generated column and domain reopen with a matching registry", () => {
  const path = createGeneratedFile("generated_match.jed");
  const db = openFile(path, envWith(geoHash("com.example/geo_hash", 1)));
  try {
    wantOK(db, "INSERT INTO t (id, a, b) VALUES (2, 5, 9)");
    wantCode(db, "INSERT INTO t (id, a, b) VALUES (3, 5, 10)", "23514");
    wantOK(db, "UPDATE t SET a = 6 WHERE id = 2");
    assert.deepEqual(ints(db, "SELECT g FROM t ORDER BY id"), [30n, 60n]);
  } finally {
    db.close();
  }
});

test("generated column and domain reopen with the function missing", () => {
  const path = createGeneratedFile("generated_missing.jed");
  const db = openFile(path, new Environment());
  try {
    // Reads never resolve the expression or the check: the stored value is read as stored.
    assert.deepEqual(ints(db, "SELECT g FROM t"), [30n]);
    // A write computing g, or applying the domain, cannot resolve them (42883).
    wantCode(db, "INSERT INTO t (id, a) VALUES (2, 1)", "42883");
    wantCode(db, "UPDATE t SET a = 1", "42883");
    wantCode(db, "UPDATE t SET b = 1", "42883");
    wantCode(db, "SELECT 1::small", "42883");
    // An UPDATE assigning neither recomputes nothing and applies no domain.
    wantOK(db, "UPDATE t SET id = 5");
    wantOK(db, "DELETE FROM t");
  } finally {
    db.close();
  }
});

for (const [name, fn] of [
  ["version", geoHash("com.example/geo_hash", 2)],
  ["component", geoHash("org.other/geo_hash", 1)],
] as const) {
  test(`generated column and domain reopen with a different ${name}`, () => {
    const path = createGeneratedFile(`generated_mismatch_${name}.jed`);
    const db = openFile(path, envWith(fn));
    try {
      // Every write that computes the stale column is refused before mutating anything.
      wantCode(db, "INSERT INTO t (id, a) VALUES (2, 1)", "XX002");
      wantCode(db, "UPDATE t SET a = 1", "XX002");
      wantCode(
        db,
        "INSERT INTO t (id, a) VALUES (1, 2) ON CONFLICT (id) DO UPDATE SET a = 9",
        "XX002",
      );
      wantCode(
        db,
        "MERGE INTO t USING (SELECT 1 AS k) s ON t.id = s.k WHEN MATCHED THEN UPDATE SET a = 9",
        "XX002",
      );
      assert.deepEqual(ints(db, "SELECT a FROM t"), [3n]);
      // Applying the stale domain check is refused too, in a write and in a cast.
      wantCode(db, "UPDATE t SET b = 1", "XX002");
      wantCode(db, "SELECT 1::small", "XX002");
      // Reads, an UPDATE touching neither, and DELETE cost nothing.
      assert.deepEqual(ints(db, "SELECT g FROM t"), [30n]);
      wantOK(db, "UPDATE t SET id = 5");
      wantOK(db, "DELETE FROM t");
    } finally {
      db.close();
    }
  });
}

test("SET EXPRESSION and re-adding a domain check re-record the dependencies", () => {
  const path = createGeneratedFile("generated_rebuild.jed");
  const v2 = (): Environment => envWith(geoHashCoarse("com.example/geo_hash", 2));
  let db = openFile(path, v2());
  // SET EXPRESSION recomputes every row under the current implementation and records it.
  wantOK(db, "ALTER TABLE t ALTER COLUMN g SET EXPRESSION AS (geo_hash(a))");
  assert.deepEqual(ints(db, "SELECT g FROM t"), [0n]); // 3 / 10
  // The domain check is re-added in one transaction: DROP, then ADD validating every value.
  wantCode(db, "UPDATE t SET b = 1", "XX002");
  wantOK(db, "BEGIN");
  wantOK(db, "ALTER DOMAIN small DROP CONSTRAINT small_check");
  wantOK(db, "ALTER DOMAIN small ADD CONSTRAINT small_check CHECK (geo_hash(VALUE) < 100)");
  wantOK(db, "COMMIT");
  wantOK(db, "INSERT INTO t (id, a, b) VALUES (2, 25, 999)");
  wantCode(db, "INSERT INTO t (id, a, b) VALUES (3, 25, 1000)", "23514");
  db.close();
  // Both persisted the v2 dependency: v2 writes, and v1 is now the stale one.
  db = openFile(path, v2());
  wantOK(db, "INSERT INTO t (id, a, b) VALUES (4, 40, 1)");
  db.close();
  db = openFile(path, envWith(geoHash("com.example/geo_hash", 1)));
  try {
    wantCode(db, "INSERT INTO t (id, a) VALUES (5, 1)", "XX002");
    wantCode(db, "SELECT 1::small", "XX002");
  } finally {
    db.close();
  }
});

test("VALIDATE CONSTRAINT re-records a domain check's dependencies", () => {
  const path = join(scratch, "domain_validate.jed");
  createFile(path, envWith(geoHash("com.example/geo_hash", 1)), [
    "CREATE DOMAIN small AS i64",
    "CREATE TABLE t (id i64 PRIMARY KEY, b small)",
    "INSERT INTO t VALUES (1, 4)",
    "ALTER DOMAIN small ADD CONSTRAINT c CHECK (geo_hash(VALUE) < 100) NOT VALID",
  ]);
  let db = openFile(path, envWith(geoHashCoarse("com.example/geo_hash", 2)));
  wantCode(db, "SELECT 1::small", "XX002");
  // VALIDATE checks every value under the current implementation, so it records it.
  wantOK(db, "ALTER DOMAIN small VALIDATE CONSTRAINT c");
  wantOK(db, "INSERT INTO t VALUES (2, 999)");
  db.close();
  db = openFile(path, envWith(geoHashCoarse("com.example/geo_hash", 2)));
  try {
    wantOK(db, "SELECT 1::small");
  } finally {
    db.close();
  }
});

test("ALTER COLUMN TYPE of a generated column checks then re-records its dependencies", () => {
  const path = createGeneratedFile("generated_retype.jed");
  // A retype keeps the stored values the recorded implementation computed: refused while stale.
  let db = openFile(path, envWith(geoHash("com.example/geo_hash", 2)));
  wantCode(db, "ALTER TABLE t ALTER COLUMN g TYPE decimal", "XX002");
  db.close();
  // Current, it converts the values and records the dependency of the new resolution.
  db = openFile(path, envWith(geoHash("com.example/geo_hash", 1)));
  wantOK(db, "ALTER TABLE t ALTER COLUMN g TYPE decimal");
  wantOK(db, "INSERT INTO t (id, a) VALUES (2, 7)");
  db.close();
  db = openFile(path, envWith(geoHash("com.example/geo_hash", 1)));
  try {
    wantOK(db, "INSERT INTO t (id, a) VALUES (3, 8)");
  } finally {
    db.close();
  }
});

test("integrityCheck skips a domain column whose check is missing or stale", () => {
  const path = createGeneratedFile("domain_integrity.jed");
  for (const env of [new Environment(), envWith(geoHash("com.example/geo_hash", 2))]) {
    const db = openFile(path, env);
    try {
      const r = db.integrityCheck("main", { level: "full", constraints: true });
      assert.deepEqual(r.findings, []);
      assert.deepEqual(r.skipped, [{ object: "t.b", reason: "missing_host_function" }]);
      assert.ok(r.ok);
    } finally {
      db.close();
    }
  }
});

test("a rename keeps a generated column's recorded dependencies", () => {
  const path = createGeneratedFile("generated_rename.jed");
  let db = openFile(path, envWith(geoHash("com.example/geo_hash", 1)));
  // A rename rewrites the generation text, not its resolution.
  wantOK(db, "ALTER TABLE t RENAME COLUMN a TO a2");
  wantOK(db, "ALTER TABLE t RENAME TO t2");
  wantOK(db, "INSERT INTO t2 (id, a2) VALUES (2, 5)");
  db.close();
  db = openFile(path, envWith(geoHash("com.example/geo_hash", 1)));
  wantOK(db, "INSERT INTO t2 (id, a2) VALUES (3, 6)");
  assert.deepEqual(ints(db, "SELECT g FROM t2 ORDER BY id"), [30n, 50n, 60n]);
  db.close();
  db = openFile(path, envWith(geoHash("com.example/geo_hash", 2)));
  try {
    wantCode(db, "INSERT INTO t2 (id, a2) VALUES (4, 7)", "XX002");
  } finally {
    db.close();
  }
});
