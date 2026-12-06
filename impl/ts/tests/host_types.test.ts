// Host types (spec/design/host-types.md): the registration surface and the host-value seams the
// corpus cannot reach (CLAUDE.md §7) — registration errors, parameter binding, the checked kernel
// result, the version-mismatch verdict, the GiST bound size limit, the reopen verdict without the
// extension — and the host_inet_table.jed golden (format v67, §8), written byte-identically and read
// back clean under the inet example extension.
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";
import { registerInet } from "../src/hostext/inet.ts";
import {
  attachMemory,
  createDatabase,
  createMemoryDatabase,
  type Database,
  EngineError,
  Environment,
  type EnvironmentBuilder,
  type HostGistOpclassSpec,
  hostValue,
  type IntegritySkip,
  openDatabase,
  type Value,
} from "../src/lib.ts";
import { Engine, execute } from "../src/tooling.ts";
import { toImage } from "../src/format.ts";
import { boolValue, render, textValue } from "../src/value.ts";
import { specPath } from "./tomlmini.ts";
import { bytesEqual } from "./util.ts";

const scratch = mkdtempSync(join(tmpdir(), "jed-host-types-"));
after(() => rmSync(scratch, { recursive: true, force: true }));

const UTF8 = new TextEncoder();
const UTF8_DECODE = new TextDecoder();

// blob is a toy host type: its body is its text, its GiST leaf key the whole body.
function blobType(version: number) {
  return {
    name: "blob",
    componentId: "test/blob",
    version,
    input: (s: string): Uint8Array => {
      if (s.startsWith("!")) throw new EngineError("invalid_text_representation", "bad blob");
      return UTF8.encode(s);
    },
    output: (b: Uint8Array): string => UTF8_DECODE.decode(b),
  };
}

// stateOf runs fn and returns the SQLSTATE it throws, "" when it succeeds.
function stateOf(fn: () => unknown): string {
  try {
    fn();
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    return `?${String(e)}`;
  }
  return "";
}

// run is one statement's rows, cells `|`-joined and rows `; `-joined, or "ERROR <code>: <message>".
function run(db: Database, sql: string, params: Value[] = []): string {
  try {
    const out: string[] = [];
    for (const row of db.query(sql, params))
      out.push(row.map((v) => (v.kind === "null" ? "NULL" : render(v))).join("|"));
    return out.join("; ");
  } catch (e) {
    if (e instanceof EngineError) return `ERROR ${e.message}`;
    throw e;
  }
}

function inetEnv(): Environment {
  return registerInet(Environment.builder()).build();
}

test("host type registration errors", () => {
  const b: EnvironmentBuilder = Environment.builder();
  const input = (): Uint8Array => new Uint8Array();
  const output = (): string => "";
  for (const [spec, want] of [
    [{ name: "Blob", componentId: "c", input, output }, "42602"],
    [{ name: "9x", componentId: "c", input, output }, "42602"],
    [{ name: "text", componentId: "c", input, output }, "42710"],
    [{ name: "int4", componentId: "c", input, output }, "42710"],
    [{ name: "record", componentId: "c", input, output }, "42710"],
    [{ name: "ok", componentId: "", input, output }, "22023"],
    [
      { name: "ok", componentId: "c", input: undefined as unknown as typeof input, output },
      "22023",
    ],
  ] as const) {
    assert.equal(
      stateOf(() => b.registerType(spec)),
      want,
      `registerType(${spec.name})`,
    );
  }
  b.registerType(blobType(0));
  assert.equal(
    stateOf(() => b.registerType(blobType(0))),
    "42710",
    "duplicate type",
  );

  const fn = (name: string, argTypes: string[], result: string, kernel: (a: Value[]) => Value) =>
    b.registerFunction({ name, argTypes, result, kernel });
  fn("blob_text", ["blob"], "text", (a) => {
    const v = a[0]!;
    if (v.kind !== "host") throw new Error("a blob argument");
    return textValue(UTF8_DECODE.decode(v.body));
  });
  fn("blob_id", ["blob"], "blob", (a) => a[0]!);
  fn("blob_has", ["blob", "blob"], "bool", () => boolValue(true));
  fn("blob_bad", ["blob"], "blob", () => textValue("x"));

  for (const [source, target, fnName, want] of [
    ["nope", "text", "blob_text", "42704"],
    ["i32", "text", "blob_text", "0A000"],
    ["blob", "blob", "blob_id", "42P17"],
    ["blob", "text", "missing", "42883"],
    ["blob", "text", "blob_text", ""],
    ["blob", "text", "blob_text", "42710"],
  ] as const) {
    assert.equal(
      stateOf(() => b.registerCast({ source, target, function: fnName, context: "explicit" })),
      want,
      `registerCast(${source}, ${target}, ${fnName})`,
    );
  }
  for (const [symbol, fnName, left, right, want] of [
    ["&", "blob_has", "blob", "blob", "42601"],
    ["=", "blob_has", "blob", "blob", "0A000"],
    ["~", "blob_has", "blob", "blob", "0A000"],
    ["@>", "blob_has", "blob", "nope", "42704"],
    ["@>", "missing", "blob", "blob", "42883"],
    ["@>", "blob_has", "blob", "blob", ""],
    ["@>", "blob_has", "blob", "blob", "42723"],
  ] as const) {
    assert.equal(
      stateOf(() => b.registerOperator({ symbol, function: fnName, left, right })),
      want,
      `registerOperator(${symbol}, ${fnName}, ${left}, ${right})`,
    );
  }
  const union = (a: Uint8Array): Uint8Array => a;
  const consistent = (): boolean => true;
  const opclassCases: [string, HostGistOpclassSpec, string][] = [
    ["nope", { name: "x", union, consistent }, "42704"],
    ["blob", { name: "", union, consistent }, "42602"],
    ["blob", { name: "x", consistent } as unknown as HostGistOpclassSpec, "22023"],
    [
      "blob",
      { name: "x", union, consistent, operators: [{ symbol: "&&", right: "blob" }] },
      "42883",
    ],
    [
      "blob",
      { name: "blob_ops", union, consistent, operators: [{ symbol: "@>", right: "blob" }] },
      "",
    ],
    ["blob", { name: "y", union, consistent }, "42710"],
  ];
  for (const [typeName, spec, want] of opclassCases) {
    assert.equal(
      stateOf(() => b.registerGistOpclass(typeName, spec)),
      want,
      `registerGistOpclass(${typeName}, ${spec.name})`,
    );
  }

  const db = createMemoryDatabase({ environment: b.build() });
  try {
    assert.equal(run(db, "CREATE TABLE t (id i32 PRIMARY KEY, v blob)"), "");
    assert.equal(run(db, "CREATE INDEX t_v ON t USING gist (v)"), "");
    const insert = "INSERT INTO t VALUES ((SELECT count(*) FROM t)::i32 + 1, $1)";
    // Parameters: a host value of the type, or text through the input; another type is 22000.
    for (const [arg, want] of [
      [hostValue("blob", UTF8.encode("a")), ""],
      [textValue("b"), ""],
      [textValue("!b"), "22P02"],
      [hostValue("other", UTF8.encode("c")), "22000"],
    ] as const) {
      assert.equal(
        stateOf(() => db.execute(insert, [arg])),
        want,
        `bind ${render(arg)}`,
      );
    }
    // A kernel result of another type is 22000 (the checked-result rule).
    assert.match(run(db, "SELECT blob_bad(v) FROM t"), /^ERROR 22000:/);
    // A table in an attached database cannot use a host type (0A000, as for every user type).
    db.attach("aux", attachMemory(), false);
    for (const [sql, want] of [
      ["CREATE TABLE aux.t (v blob)", "0A000"],
      ["CREATE TABLE aux.u (v blob[])", "0A000"],
      ["CREATE TABLE aux.w (id i32)", ""],
      ["ALTER TABLE aux.w ADD COLUMN v blob", "0A000"],
    ] as const) {
      assert.equal(
        stateOf(() => db.execute(sql)),
        want,
        sql,
      );
    }
    // A leaf bound over 1024 bytes is 54000 at the write.
    assert.equal(
      stateOf(() => db.execute("INSERT INTO t VALUES (99, $1)", [textValue("x".repeat(1025))])),
      "54000",
    );
    assert.equal(
      stateOf(() => db.execute("INSERT INTO t VALUES (99, $1)", [textValue("x".repeat(1024))])),
      "",
    );
  } finally {
    db.close();
  }
});

// A file reopened with a different version of a host type is XX002 for the column, naming both
// identities (host-types.md §9).
test("host type version mismatch", () => {
  const path = join(scratch, "v.jed");
  const env = (v: number) => Environment.builder().registerType(blobType(v)).build();
  let db = createDatabase(path, { skipFsync: true, environment: env(1) });
  db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v blob)");
  db.execute("INSERT INTO t VALUES (1, 'a')");
  db.close();
  db = openDatabase(path, { skipFsync: true, environment: env(2) });
  try {
    assert.throws(
      () => db.query("SELECT v FROM t"),
      (e: unknown) =>
        e instanceof EngineError &&
        e.code() === "XX002" &&
        e.message.includes(
          'component "test/blob" version 1, but component "test/blob" version 2 is registered',
        ),
    );
  } finally {
    db.close();
  }
});

function checkIntegrity(db: Database, skips: IntegritySkip[] = []): void {
  const r = db.integrityCheck("main");
  assert.deepEqual(r.findings, []);
  assert.deepEqual(r.skipped, skips);
}

// A VIRTUAL generated host column stays virtual across a reopen: the flags byte carries bit0
// generated_virtual (format.md v62/v67), so the value is computed, not read from the NULL slot.
test("reopen keeps a virtual host column virtual", () => {
  const path = join(scratch, "virtual.jed");
  let db = createDatabase(path, { skipFsync: true, environment: inetEnv() });
  for (const sql of [
    "CREATE TABLE vg (a text, b inet GENERATED ALWAYS AS (a::inet) VIRTUAL, c cidr GENERATED ALWAYS AS (a::cidr) STORED)",
    "INSERT INTO vg (a) VALUES ('10.1.0.0/16')",
  ])
    assert.equal(run(db, sql), "", sql);
  db.close();
  db = openDatabase(path, { skipFsync: true, environment: inetEnv() });
  for (const [sql, want] of [
    ["SELECT b, c FROM vg", "10.1.0.0/16|10.1.0.0/16"],
    ["UPDATE vg SET a = '10.2.0.0/16'", ""],
    ["SELECT b, c FROM vg", "10.2.0.0/16|10.2.0.0/16"],
  ])
    assert.equal(run(db, sql), want, sql);
  db.close();
});

// A host type persists by identity: reopening with the extension sees the data and uses the GiST
// index; reopening without it makes the type unavailable per object (host-types.md §9).
test("inet reopen verdict", () => {
  const path = join(scratch, "inet.jed");
  let db = createDatabase(path, { skipFsync: true, environment: inetEnv() });
  for (const sql of [
    "CREATE TABLE hosts (id i32 PRIMARY KEY, addr inet NOT NULL, net cidr, tags inet[], note text)",
    "INSERT INTO hosts VALUES (1, '192.168.1.5/24', '192.168.1.0/24', '{1.2.3.4}', 'a'), (2, '10.1.2.3', '10.0.0.0/8', NULL, 'b'), (3, '::1', NULL, NULL, 'c')",
    "CREATE INDEX hosts_addr ON hosts USING gist (addr inet_ops)",
    "CREATE TABLE other (id i32 PRIMARY KEY)",
    "INSERT INTO other VALUES (1), (2)",
  ])
    assert.equal(run(db, sql), "", sql);
  db.close();

  const expect = (sql: string, want: string) => assert.equal(run(db, sql), want, sql);
  db = openDatabase(path, { skipFsync: true, environment: inetEnv() });
  expect(
    "SELECT id, addr, net, tags FROM hosts ORDER BY addr",
    "2|10.1.2.3|10.0.0.0/8|NULL; 1|192.168.1.5/24|192.168.1.0/24|{1.2.3.4}; 3|::1|NULL|NULL",
  );
  expect("SELECT id FROM hosts WHERE addr << '10.0.0.0/8'", "2");
  db.close();

  db = openDatabase(path, { skipFsync: true, environment: new Environment() });
  const unavailable = 'ERROR XX002: type "inet" is not available: it is not registered';
  expect("SELECT count(*) FROM hosts", "3");
  expect("SELECT id, note FROM hosts ORDER BY id", "1|a; 2|b; 3|c");
  expect("SELECT * FROM hosts", unavailable);
  expect("SELECT addr FROM hosts", unavailable);
  expect("INSERT INTO hosts (id, addr) VALUES (9, NULL)", unavailable);
  expect("DELETE FROM hosts", unavailable);
  expect("UPDATE hosts SET note = 'z'", unavailable);
  expect("CREATE INDEX hosts_note ON hosts (note)", unavailable);
  expect("ALTER TABLE hosts ADD COLUMN extra i32", unavailable);
  expect("ALTER TABLE hosts RENAME TO h2", unavailable);
  expect("REINDEX TABLE hosts", unavailable);
  expect("SELECT * FROM (SELECT id FROM hosts) s ORDER BY id", "1; 2; 3");
  expect("SELECT count(*) FROM other", "2");
  // A commit while the opclass is unknown rewrites the GiST tree from its unchanged leaves.
  expect("INSERT INTO other VALUES (3)", "");
  expect("SELECT count(*) FROM other", "3");
  checkIntegrity(db, [{ object: "hosts_addr", reason: "missing_host_type" }]);
  db.close();

  // The extension is back: the index serves queries again, and the next commit restores the tree's
  // real interior bounds.
  db = openDatabase(path, { skipFsync: true, environment: inetEnv() });
  checkIntegrity(db);
  expect("SELECT id FROM hosts WHERE addr && '192.168.0.0/16'", "1");
  expect("INSERT INTO hosts VALUES (4, '192.168.7.7', NULL, NULL, 'd')", "");
  expect("SELECT id FROM hosts WHERE addr && '192.168.0.0/16' ORDER BY id", "1; 4");
  checkIntegrity(db);
  db.close();

  db = openDatabase(path, { skipFsync: true, environment: new Environment() });
  // Dropping the unavailable columns is the one ALTER TABLE allowed; with them gone the table is
  // ordinary again.
  expect("ALTER TABLE hosts DROP COLUMN note, DROP COLUMN addr", unavailable);
  expect("ALTER TABLE hosts DROP COLUMN addr, DROP COLUMN net, DROP COLUMN tags", "");
  expect("INSERT INTO hosts VALUES (9, 'n')", "");
  expect("SELECT * FROM hosts ORDER BY id", "1|a; 2|b; 3|c; 4|d; 9|n");
  expect("DROP TABLE hosts", "");
  expect("SELECT count(*) FROM other", "3");
  checkIntegrity(db);
  db.close();
});

// host_inet_table.jed's page size: its IPv6 values make rows wider than a 256-byte page admits.
const HOST_INET_GOLDEN_PAGE_SIZE = 1024;

// The host_inet_table.jed statements (format v67, host-types.md §8) — inet/cidr columns, a domain
// over cidr, an inet[] column, a composite with an inet field, a GiST index over inet (six rows, so
// a split and an interior union), an expression index whose host function takes inet, and a cidr
// PRIMARY KEY. Must match spec/fileformat/verify.rb's HOST_INET_TABLE.
const HOST_INET_GOLDEN_SQL = [
  "CREATE TYPE endpoint AS (addr inet, port i32)",
  "CREATE DOMAIN subnet AS cidr",
  "CREATE TABLE t (id i32 PRIMARY KEY, a inet NOT NULL, n subnet, tags inet[], e endpoint)",
  "INSERT INTO t VALUES (1, '192.168.1.5/24', '192.168.1.0/24', '{10.0.0.1,::1}', ROW('10.1.2.3', 80)), " +
    "(2, '10.1.2.3', '10.0.0.0/8', NULL, NULL), " +
    "(3, '::1', '::/0', '{}', ROW('2001:db8::1', 443)), " +
    "(4, '2001:db8::5/64', NULL, '{NULL}', NULL), " +
    "(5, '10.9.8.7/16', '10.9.0.0/16', NULL, NULL), " +
    "(6, '172.16.0.1/12', '172.16.0.0/12', NULL, NULL)",
  "CREATE INDEX t_a ON t USING gist (a inet_ops)",
  "CREATE INDEX t_masklen ON t (masklen(a))",
  "CREATE TABLE k (n cidr PRIMARY KEY)",
  "INSERT INTO k VALUES ('10.0.0.0/8'), ('10.1.0.0/16'), ('::/0')",
];

const HOST_INET_FIXTURE = specPath("fileformat/fixtures/host_inet_table.jed");

test("host_inet_table.jed: the TS core writes the golden byte-identically", () => {
  const db = new Engine(inetEnv());
  db.pageSize = HOST_INET_GOLDEN_PAGE_SIZE;
  for (const sql of HOST_INET_GOLDEN_SQL) execute(db, sql);
  const image = toImage(db, HOST_INET_GOLDEN_PAGE_SIZE, 1n);
  const want = new Uint8Array(readFileSync(HOST_INET_FIXTURE));
  assert.ok(
    bytesEqual(image, want),
    `host_inet_table.jed: serialized bytes differ (got ${image.length} B, want ${want.length} B)`,
  );
});

test("host_inet_table.jed: reads back through both indexes and checks clean", () => {
  const path = join(scratch, "g.jed");
  writeFileSync(path, readFileSync(HOST_INET_FIXTURE));
  const db = openDatabase(path, { skipFsync: true, environment: inetEnv() });
  try {
    for (const [sql, want] of [
      [
        "SELECT id, a, n, tags, e FROM t ORDER BY id",
        "1|192.168.1.5/24|192.168.1.0/24|{10.0.0.1,::1}|(10.1.2.3,80); 2|10.1.2.3|10.0.0.0/8|NULL|NULL; 3|::1|::/0|{}|(2001:db8::1,443); 4|2001:db8::5/64|NULL|{NULL}|NULL; 5|10.9.8.7/16|10.9.0.0/16|NULL|NULL; 6|172.16.0.1/12|172.16.0.0/12|NULL|NULL",
      ],
      ["SELECT id FROM t WHERE a << '10.0.0.0/8' ORDER BY id", "2; 5"],
      ["SELECT id FROM t WHERE masklen(a) = 128 ORDER BY id", "3"],
      ["SELECT n FROM k ORDER BY n", "10.0.0.0/8; 10.1.0.0/16; ::/0"],
    ] as const)
      assert.equal(run(db, sql), want, sql);
    // Under the extension the golden checks clean at every level, its GiST and expression indexes
    // included (nothing skipped).
    for (const level of ["quick", "full"] as const) {
      const r = db.integrityCheck("main", { level, maxFindings: 0, constraints: level === "full" });
      assert.deepEqual(r.findings, [], level);
      assert.deepEqual(r.skipped, [], level);
    }
  } finally {
    db.close();
  }
});
