// EXCLUDE with a host operator (spec/design/builtin-registration.md §7 step 7d, format v87): the
// parts the corpus cannot reach (CLAUDE.md §7) — registration errors the example extensions do not
// provoke, a lossy consistent the probe must recheck, a file reopened under another registry (the
// backing index records the operator's function: a changed one refuses writes until REINDEX), and
// ALTER COLUMN … TYPE re-resolving the operator. The SQL behavior is
// spec/conformance/suites/query/host_inet_exclude.test and types/host_gist_exclude_jed.test.
// Mirrors impl/go/host_exclude_test.go.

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
  type EnvironmentBuilder,
  openDatabase,
} from "../src/lib.ts";
import { boolValue, type Value } from "../src/value.ts";
import { queryOutcome } from "./util.ts";

const ZONE_COMPONENT = "com.example/zone";

function bandFloor(v: bigint): bigint {
  const q = v / 10n;
  return v % 10n < 0n ? q - 1n : q;
}

function intOf(v: Value): bigint {
  if (v.kind === "int") return v.int;
  if (v.kind === "host" && v.int !== undefined) return v.int;
  throw new Error(`expected an integer, got ${v.kind}`);
}

function zoneType(b: EnvironmentBuilder): EnvironmentBuilder {
  return b.registerType({
    name: "zone",
    componentId: ZONE_COMPONENT,
    class: "int64",
    input: (s: string): bigint => BigInt(s),
    output: (v: bigint): string => v.toString(),
  });
}

// zoneEnv registers zone (an int64-class type) with `&&` (same tens band; its own commutator, its
// function at fnVersion — without a component identity when noID), `<->` (its own commutator, not in
// the opclass), `<<` (no commutator) and a GiST opclass zone_ops listing `&&`, `<<` and the type's
// `=`, whose consistent admits every bound (lossy: the probe must recheck).
function zoneEnv(fnVersion: number, noID = false): Environment {
  return zoneType(Environment.builder())
    .registerFunction({
      name: "zone_same",
      argTypes: ["zone", "zone"],
      result: "bool",
      kernel: (_ctx, args) => boolValue(bandFloor(intOf(args[0]!)) === bandFloor(intOf(args[1]!))),
      volatility: "immutable",
      ...(noID ? {} : { componentId: ZONE_COMPONENT, semanticVersion: fnVersion }),
    })
    .registerFunction({
      name: "zone_dist",
      argTypes: ["zone", "zone"],
      result: "bool",
      kernel: (_ctx, args) => boolValue(intOf(args[0]!) !== intOf(args[1]!)),
      volatility: "immutable",
      componentId: ZONE_COMPONENT,
    })
    .registerFunction({
      name: "zone_below",
      argTypes: ["zone", "zone"],
      result: "bool",
      kernel: (_ctx, args) => boolValue(intOf(args[0]!) < intOf(args[1]!)),
      volatility: "immutable",
      componentId: ZONE_COMPONENT,
    })
    .registerOperator({
      symbol: "&&",
      function: "zone_same",
      left: "zone",
      right: "zone",
      commutator: "&&",
    })
    .registerOperator({
      symbol: "<->",
      function: "zone_dist",
      left: "zone",
      right: "zone",
      commutator: "<->",
    })
    .registerOperator({ symbol: "<<", function: "zone_below", left: "zone", right: "zone" })
    .registerGistOpclass("zone", {
      name: "zone_ops",
      operators: [
        { symbol: "&&", right: "zone" },
        { symbol: "<<", right: "zone" },
        { symbol: "=", right: "zone" },
      ],
      union: () => new Uint8Array(0),
      leafKey: () => new Uint8Array(0),
      consistent: () => true,
    })
    .build();
}

const scratch = mkdtempSync(join(tmpdir(), "jed-host-exclude-"));
after(() => rmSync(scratch, { recursive: true, force: true }));

function openFile(path: string, env: Environment): Database {
  return openDatabase(path, { skipFsync: true, environment: env });
}

function createFile(name: string, env: Environment, stmts: string[]): string {
  const path = join(scratch, name);
  const db = createDatabase(path, { skipFsync: true, environment: env });
  for (const s of stmts) db.execute(s);
  db.close();
  return path;
}

function codeOf(db: Database, sql: string): string | null {
  try {
    queryOutcome(db, sql);
    return null;
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    throw e;
  }
}

function wantCode(db: Database, sql: string, code: string): void {
  assert.equal(codeOf(db, sql), code, sql);
}

function wantOK(db: Database, sql: string): void {
  queryOutcome(db, sql);
}

function ints(db: Database, sql: string): bigint[] {
  const o = queryOutcome(db, sql);
  if (o.kind !== "query") throw new Error(`expected a query result for ${sql}`);
  return o.rows.map((r) => intOf(r[0]!));
}

// The probe rechecks every candidate a lossy consistent admits; the registration rules hold.
test("host exclusion rechecks candidates and keeps PostgreSQL's rules", () => {
  const db = createMemoryDatabase({ environment: zoneEnv(1) });
  try {
    wantOK(db, "CREATE TABLE z (id i64 PRIMARY KEY, v zone, EXCLUDE USING gist (v WITH &&))");
    wantOK(db, "INSERT INTO z VALUES (1, '12'), (2, '25'), (3, '31'), (4, NULL)");
    wantCode(db, "INSERT INTO z VALUES (5, '19')", "23P01");
    wantOK(db, "INSERT INTO z VALUES (5, '40')");
    wantCode(db, "INSERT INTO z VALUES (6, '55'), (7, '51')", "23P01");
    wantCode(db, "UPDATE z SET v = '33' WHERE id = 1", "23P01");
    wantOK(db, "UPDATE z SET v = '18' WHERE id = 1");
    // The type's `=` through the opclass.
    wantOK(db, "CREATE TABLE e (v zone, EXCLUDE USING gist (v zone_ops WITH =))");
    wantOK(db, "INSERT INTO e VALUES ('12'), ('13')");
    wantCode(db, "INSERT INTO e VALUES ('13')", "23P01");
    assert.deepEqual(ints(db, "SELECT count(*) FROM e WHERE v = '12'"), [1n]);
    // Self-commutative but outside the opclass; listed but not its own commutator; no (zone, zone)
    // form; another opclass name.
    wantCode(db, "CREATE TABLE bad (v zone, EXCLUDE USING gist (v WITH <->))", "42809");
    wantCode(db, "CREATE TABLE bad (v zone, EXCLUDE USING gist (v WITH <<))", "42809");
    wantCode(db, "CREATE TABLE bad (v zone, EXCLUDE USING gist (v WITH ~=))", "42883");
    wantCode(db, "CREATE TABLE bad (v zone, EXCLUDE USING gist (v other_ops WITH &&))", "42704");
  } finally {
    db.close();
  }

  // A function without a component identity cannot be recorded.
  const nid = createMemoryDatabase({ environment: zoneEnv(0, true) });
  try {
    wantCode(nid, "CREATE TABLE bad (v zone, EXCLUDE USING gist (v WITH &&))", "42P17");
    wantOK(nid, "CREATE TABLE ok (v zone, EXCLUDE USING gist (v WITH =))");
  } finally {
    nid.close();
  }
});

// `=` in an opclass is the type's own equality: listed over another right type it is 42883.
test("= in a host GiST opclass is the type's own equality", () => {
  const b = Environment.builder().registerType({
    name: "q",
    componentId: ZONE_COMPONENT,
    class: "int64",
    input: (s: string): bigint => BigInt(s),
    output: (v: bigint): string => v.toString(),
  });
  assert.throws(
    () =>
      b.registerGistOpclass("q", {
        name: "q_ops",
        operators: [{ symbol: "=", right: "i64" }],
        union: () => new Uint8Array(0),
        consistent: () => true,
      }),
    (e: unknown) => e instanceof EngineError && e.code() === "42883",
  );
});

function createZoneFile(name: string): string {
  return createFile(name, zoneEnv(1), [
    "CREATE TABLE z (id i64 PRIMARY KEY, v zone, EXCLUDE USING gist (v WITH &&))",
    "INSERT INTO z VALUES (1, '12'), (2, '25')",
  ]);
}

// Reopened under the same registration the constraint holds; under another version of the
// operator's function writes are XX002 while reads go on and integrityCheck skips the constraint,
// until REINDEX re-records it; with the opclass gone the type is unavailable (XX002 for a write).
test("host exclusion reopen: stale function, REINDEX, missing opclass", () => {
  const path = createZoneFile("exclude_host.jed");
  let db = openFile(path, zoneEnv(1));
  wantCode(db, "INSERT INTO z VALUES (3, '17')", "23P01");
  wantOK(db, "INSERT INTO z VALUES (3, '37')");
  let r = db.integrityCheck("main", { level: "full" });
  assert.deepEqual([r.findings, r.skipped], [[], []]);
  db.close();

  db = openFile(path, zoneEnv(2));
  assert.deepEqual(ints(db, "SELECT id FROM z ORDER BY id"), [1n, 2n, 3n]);
  wantCode(db, "INSERT INTO z VALUES (4, '47')", "XX002");
  wantCode(db, "UPDATE z SET v = '38' WHERE id = 3", "XX002");
  r = db.integrityCheck("main", { level: "full" });
  assert.ok(
    r.skipped.some((s) => s.object === "z_v_excl" && s.reason === "missing_host_function"),
    `integrity skipped ${JSON.stringify(r.skipped)}, want z_v_excl missing_host_function`,
  );
  wantOK(db, "REINDEX INDEX z_v_excl");
  wantOK(db, "INSERT INTO z VALUES (4, '47')");
  wantCode(db, "INSERT INTO z VALUES (5, '41')", "23P01");
  db.close();

  db = openFile(path, zoneEnv(2));
  wantOK(db, "INSERT INTO z VALUES (5, '57')");
  db.close();
  db = openFile(path, zoneEnv(1));
  wantCode(db, "INSERT INTO z VALUES (6, '67')", "XX002");
  db.close();

  // The opclass and operators gone: the type is unavailable for a write (host-types.md §9).
  db = openFile(path, zoneType(Environment.builder()).build());
  try {
    assert.deepEqual(ints(db, "SELECT id FROM z WHERE id < 3 ORDER BY id"), [1n, 2n]);
    wantCode(db, "INSERT INTO z VALUES (6, '67')", "XX002");
  } finally {
    db.close();
  }
});

// ALTER COLUMN … TYPE re-resolves the operator under the new type: an i64 `=` element becomes the
// zone opclass's `=`, recorded and reopened.
test("ALTER COLUMN TYPE re-resolves a host exclusion operator", () => {
  const path = createFile("exclude_retype.jed", zoneEnv(1), [
    "CREATE TABLE z (id i64 PRIMARY KEY, v i64, EXCLUDE USING gist (v WITH =))",
    "INSERT INTO z VALUES (1, 12), (2, 25)",
    "ALTER TABLE z ALTER COLUMN v TYPE zone USING v::text::zone",
  ]);
  const db = openFile(path, zoneEnv(1));
  try {
    wantCode(db, "INSERT INTO z VALUES (3, '12')", "23P01");
    wantOK(db, "INSERT INTO z VALUES (3, '13')");
    assert.deepEqual(ints(db, "SELECT id FROM z WHERE v = '13'"), [3n]);
  } finally {
    db.close();
  }
});
