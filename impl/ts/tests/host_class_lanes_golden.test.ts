// The host_class_lanes_table.jed golden (format v83; spec/design/builtin-registration.md §7 step 6c
// item 6d, host-types.md §2.1, §8): the layouts example extension's host types of the float, decimal,
// interval and jsonb classes and its time_io type, and (v89, step 7f) money2(8,2) and money2(20,4)
// columns in numeric(p,s)'s 4- and 16-byte slots, written byte-identically and read back. Mirrors
// impl/go/host_class_lanes_golden_test.go.

import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";
import { registerLayouts } from "../src/hostext/layouts.ts";
import { type Database, EngineError, Environment, openDatabase } from "../src/lib.ts";
import { Engine, execute } from "../src/tooling.ts";
import { toImage } from "../src/format.ts";
import { render } from "../src/value.ts";
import { specPath } from "./tomlmini.ts";
import { bytesEqual } from "./util.ts";

const scratch = mkdtempSync(join(tmpdir(), "jed-host-class-lanes-"));
after(() => rmSync(scratch, { recursive: true, force: true }));

// The golden's page size (host_layouts_table.jed's).
const PAGE_SIZE = 1024;

// Must match spec/fileformat/verify.rb's HOST_CLASS_LANES_TABLE and Go's hostClassLanesGoldenSQL.
const HOST_CLASS_LANES_GOLDEN_SQL = [
  "CREATE TYPE lreading AS (t celsius, s lapse)",
  "CREATE TABLE t (c celsius PRIMARY KEY, k kelvin, m money2, s lapse(1), d doc, w tod, xs celsius[], r lreading, " +
    "p money2(8,2), pw money2(20,4))",
  "INSERT INTO t VALUES ('21.5', '300.25', '19.99', '1 day 1.26 seconds', '{\"a\": 1}', '08:00', '{1.5,NULL}', " +
    "ROW('-3', '2 hours'), '12.345', '1.23456'), ('-40', NULL, '-0.004', NULL, NULL, '24:00:00', '{}', NULL, '-999999.99', NULL)",
  "CREATE INDEX t_m ON t (m)",
  "CREATE INDEX t_p ON t (p)",
  "CREATE INDEX t_s ON t (s)",
  "CREATE TABLE d (id i32 PRIMARY KEY, c celsius DEFAULT '1.5', m money2 DEFAULT '2.50', " +
    "s lapse DEFAULT '1 day', j doc DEFAULT '[]')",
  "INSERT INTO d (id) VALUES (1), (2)",
];

const FIXTURE = specPath("fileformat/fixtures/host_class_lanes_table.jed");

function layoutsEnv(): Environment {
  return registerLayouts(Environment.builder()).build();
}

function run(db: Database, sql: string): string {
  const out: string[] = [];
  const rows = db.query(sql);
  try {
    for (const row of rows) out.push(row.map((v) => render(v)).join("|"));
  } finally {
    rows.close();
  }
  return out.join("; ");
}

function stateOf(fn: () => unknown): string {
  try {
    fn();
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    throw e;
  }
  return "";
}

test("host_class_lanes_table.jed: the TS core writes the golden byte-identically", () => {
  const db = new Engine(layoutsEnv());
  db.pageSize = PAGE_SIZE;
  for (const sql of HOST_CLASS_LANES_GOLDEN_SQL) execute(db, sql);
  const image = toImage(db, PAGE_SIZE, 1n);
  const want = new Uint8Array(readFileSync(FIXTURE));
  assert.ok(
    bytesEqual(image, want),
    `host_class_lanes_table.jed: serialized bytes differ (got ${image.length} B, want ${want.length} B)`,
  );
});

// The golden opens with the extension and reads back its rows through its keys and indexes; without
// the extension the file opens but a column of an unregistered type is XX002.
test("host_class_lanes_table.jed: reads back, and is XX002 without the extension", () => {
  const path = join(scratch, "host_class_lanes.jed");
  writeFileSync(path, readFileSync(FIXTURE));
  let db = openDatabase(path, { skipFsync: true, environment: layoutsEnv() });
  try {
    for (const [sql, want] of [
      [
        "SELECT c, k, m, s, d, w, xs, r FROM t ORDER BY c",
        '-40C|NULL|-0.004|NULL|NULL|24:00:00|{}|NULL; 21.5C|300.25|19.99|1 day 00:00:01.3|{"a": 1}|08:00:00|{1.5C,NULL}|(-3C,02:00:00)',
      ],
      ["SELECT w FROM t WHERE c = celsius '21.5'", "08:00:00"],
      ["SELECT c FROM t WHERE m = money2 '19.990'", "21.5C"],
      ["SELECT c, p, pw FROM t WHERE p < money2 '0'", "-40C|-999999.99|NULL"],
      ["SELECT p, pw FROM t ORDER BY p DESC", "12.35|1.2346; -999999.99|NULL"],
      ["SELECT c FROM t WHERE s = lapse '24 hours 1.3 seconds'", "21.5C"],
      ["SELECT id, c, m, s, j FROM d ORDER BY id", "1|1.5C|2.50|1 day|[]; 2|1.5C|2.50|1 day|[]"],
    ] as const)
      assert.equal(run(db, sql), want, sql);
    for (const level of ["quick", "full"] as const) {
      const r = db.integrityCheck("main", { level, maxFindings: 0, constraints: level === "full" });
      assert.deepEqual(r.findings, [], level);
      assert.deepEqual(r.skipped, [], level);
    }
  } finally {
    db.close();
  }
  db = openDatabase(path, { skipFsync: true, environment: new Environment() });
  try {
    for (const sql of ["SELECT m FROM t", "SELECT d FROM t", "SELECT c FROM t", "SELECT p FROM t"])
      assert.equal(
        stateOf(() => db.query(sql)),
        "XX002",
        sql,
      );
  } finally {
    db.close();
  }
});
