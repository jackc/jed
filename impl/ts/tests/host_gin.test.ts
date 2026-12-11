// Host GIN opclasses (spec/design/builtin-registration.md §7 step 7e, format v88): the parts the
// corpus cannot reach (CLAUDE.md §7) — registration errors the example extensions do not provoke, a
// parameter query, the everything mode, long terms cut at 128 bytes, and a file reopened under another
// registry (the index records its opclass: a changed one is skipped by reads and refuses writes until
// REINDEX). The SQL behavior is spec/conformance/suites/types/host_gin_opclass_jed.test. Mirrors
// impl/go/host_gin_test.go.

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
  type HostGinOpclassSpec,
  openDatabase,
} from "../src/lib.ts";
import { boolValue, render, textValue, type Value } from "../src/value.ts";
import { queryOutcome } from "./util.ts";

const TAGZ_COMPONENT = "com.example/tagz";
const UTF8 = new TextEncoder();
const UTF8_DECODE = new TextDecoder();

// fields is a body's space-separated words, empty ones dropped.
function fields(body: Uint8Array): Uint8Array[] {
  return UTF8_DECODE.decode(body)
    .split(" ")
    .filter((w) => w !== "")
    .map((w) => UTF8.encode(w));
}

function words(v: Value): string[] {
  const body = v.kind === "host" && v.body !== undefined ? v.body : new Uint8Array(0);
  return UTF8_DECODE.decode(body)
    .split(" ")
    .filter((w) => w !== "");
}

function bodyOf(v: Value): Uint8Array {
  return v.kind === "host" && v.body !== undefined ? v.body : new Uint8Array(0);
}

// tagzEnv registers tagz (varbytes; space-separated words) with `@>` (every word), `&&` (a shared
// word) and `~~~` (always true), and a GIN opclass tagz_ops at opclassVersion listing all three: `@>`
// all, `&&` any, `~~~` everything. withOpclass false registers the type and operators only.
function tagzEnv(opclassVersion: number, withOpclass: boolean): Environment {
  const b = Environment.builder()
    .registerType({
      name: "tagz",
      componentId: TAGZ_COMPONENT,
      input: (s: string) => UTF8.encode(s),
      output: (body: Uint8Array) => UTF8_DECODE.decode(body),
    })
    .registerFunction({
      name: "tagz_all",
      argTypes: ["tagz", "tagz"],
      result: "bool",
      kernel: (_ctx, args) => {
        const a = words(args[0]!);
        return boolValue(words(args[1]!).every((w) => a.includes(w)));
      },
      volatility: "immutable",
      componentId: TAGZ_COMPONENT,
    })
    .registerFunction({
      name: "tagz_any",
      argTypes: ["tagz", "tagz"],
      result: "bool",
      kernel: (_ctx, args) => {
        const a = words(args[0]!);
        return boolValue(words(args[1]!).some((w) => a.includes(w)));
      },
      volatility: "immutable",
      componentId: TAGZ_COMPONENT,
    })
    .registerFunction({
      name: "tagz_true",
      argTypes: ["tagz", "tagz"],
      result: "bool",
      kernel: () => boolValue(true),
      volatility: "immutable",
      componentId: TAGZ_COMPONENT,
    })
    .registerOperator({ symbol: "@>", function: "tagz_all", left: "tagz", right: "tagz" })
    .registerOperator({
      symbol: "&&",
      function: "tagz_any",
      left: "tagz",
      right: "tagz",
      commutator: "&&",
    })
    .registerOperator({ symbol: "~~~", function: "tagz_true", left: "tagz", right: "tagz" });
  if (withOpclass)
    b.registerGinOpclass("tagz", {
      name: "tagz_ops",
      operators: [
        { symbol: "@>", right: "tagz" },
        { symbol: "&&", right: "tagz" },
        { symbol: "~~~", right: "tagz" },
      ],
      extractValue: fields,
      extractQuery: (symbol, q) => {
        if (symbol === "@>") return { terms: fields(bodyOf(q)), mode: "all" };
        if (symbol === "&&") return { terms: fields(bodyOf(q)), mode: "any" };
        return { terms: [], mode: "everything" };
      },
      version: opclassVersion,
    });
  return b.build();
}

function codeOfThrown(f: () => unknown): string | null {
  try {
    f();
    return null;
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    throw e;
  }
}

function codeOf(db: Database, sql: string): string | null {
  return codeOfThrown(() => queryOutcome(db, sql));
}

function wantCode(db: Database, sql: string, code: string): void {
  assert.equal(codeOf(db, sql), code, sql);
}

function wantOK(db: Database, sql: string): void {
  queryOutcome(db, sql);
}

function ids(db: Database, sql: string): bigint[] {
  const o = queryOutcome(db, sql);
  if (o.kind !== "query") throw new Error(`expected a query result for ${sql}`);
  return o.rows.map((r) => {
    const v = r[0]!;
    if (v.kind !== "int") throw new Error(`expected an integer, got ${v.kind}`);
    return v.int;
  });
}

function planText(db: Database, sql: string, params: Value[] = []): string {
  const o = queryOutcome(db, sql, params);
  if (o.kind !== "query") throw new Error(`expected a query result for ${sql}`);
  return o.rows.map((r) => r.map((v) => render(v)).join(" ")).join(" ");
}

const scratch = mkdtempSync(join(tmpdir(), "jed-host-gin-"));
after(() => rmSync(scratch, { recursive: true, force: true }));

function openFile(path: string, env: Environment): Database {
  return openDatabase(path, { skipFsync: true, environment: env });
}

test("host GIN opclass registration errors", () => {
  const base = (): EnvironmentBuilder =>
    Environment.builder()
      .registerType({
        name: "tg",
        componentId: "com.example/tg",
        input: (s: string) => UTF8.encode(s),
        output: (body: Uint8Array) => UTF8_DECODE.decode(body),
      })
      .registerType({
        name: "fz",
        componentId: "com.example/fz",
        class: "float64",
        input: () => 0,
        output: () => "",
      });
  const ok = (): Uint8Array[] => [];
  const q = (): { terms: Uint8Array[]; mode: "any" } => ({ terms: [], mode: "any" });
  const cases: [string, string, string, HostGinOpclassSpec][] = [
    ["unknown type", "nope", "42704", { name: "x", extractValue: ok, extractQuery: q }],
    ["empty name", "tg", "42602", { name: "", extractValue: ok, extractQuery: q }],
    [
      "no routines",
      "tg",
      "22023",
      { name: "x", extractValue: ok } as unknown as HostGinOpclassSpec,
    ],
    [
      "unregistered operator",
      "tg",
      "42883",
      {
        name: "x",
        extractValue: ok,
        extractQuery: q,
        operators: [{ symbol: "@>", right: "tg" }],
      },
    ],
    ["float class", "fz", "0A000", { name: "x", extractValue: ok, extractQuery: q }],
  ];
  for (const [name, typ, code, op] of cases) {
    assert.equal(
      codeOfThrown(() => base().registerGinOpclass(typ, op)),
      code,
      name,
    );
  }
  const b = base().registerGinOpclass("tg", { name: "x", extractValue: ok, extractQuery: q });
  assert.equal(
    codeOfThrown(() =>
      b.registerGinOpclass("tg", { name: "y", extractValue: ok, extractQuery: q }),
    ),
    "42710",
    "duplicate",
  );
});

// A parameter query reads the index; the everything mode reads every row; a term past 128 bytes is
// cut, so two long words sharing their first 128 bytes share a term and the recheck tells them apart.
test("host GIN opclass queries", () => {
  const db = createMemoryDatabase({ environment: tagzEnv(0, true) });
  try {
    const long = "k".repeat(130);
    wantOK(db, "CREATE TABLE g (id i64 PRIMARY KEY, v tagz)");
    wantOK(
      db,
      `INSERT INTO g VALUES (1, 'a b'), (2, 'b c'), (3, NULL), (4, '${long}x'), (5, '${long}y')`,
    );
    wantOK(
      db,
      "INSERT INTO g SELECT g, ('f' || g::text)::text::tagz FROM generate_series(10, 300) AS s(g)",
    );
    wantOK(db, "CREATE INDEX g_v ON g USING gin (v)");
    const o = queryOutcome(db, "SELECT id FROM g WHERE v @> $1::tagz ORDER BY id", [
      textValue("b"),
    ]);
    assert.equal(o.kind, "query");
    if (o.kind === "query")
      assert.deepEqual(
        o.rows.map((r) => render(r[0]!)),
        ["1", "2"],
      );
    const plan = planText(db, "EXPLAIN SELECT id FROM g WHERE v @> $1::tagz", [textValue("b")]);
    assert.ok(plan.includes("GIN bound: using g_v"), `param plan ${plan}`);
    assert.deepEqual(ids(db, "SELECT id FROM g WHERE v ~~~ 'z' AND id < 10 ORDER BY id"), [
      1n,
      2n,
      4n,
      5n,
    ]);
    assert.deepEqual(ids(db, `SELECT id FROM g WHERE v && '${long}y' ORDER BY id`), [5n]);
    const r = db.integrityCheck("main", { level: "full" });
    assert.deepEqual([r.findings, r.skipped], [[], []]);
  } finally {
    db.close();
  }
});

// Reopened under another opclass version the index is skipped by reads (the rows stay right) and
// refuses writes (XX002) until REINDEX re-records it; with no opclass at all a write is XX002 too.
test("host GIN opclass reopened under another registry", () => {
  const path = join(scratch, "gin_host.jed");
  const c = createDatabase(path, { skipFsync: true, environment: tagzEnv(1, true) });
  for (const s of [
    "CREATE TABLE g (id i64 PRIMARY KEY, v tagz)",
    "INSERT INTO g VALUES (1, 'a b'), (2, 'b c')",
    "CREATE INDEX g_v ON g USING gin (v tagz_ops)",
  ])
    c.execute(s);
  c.close();
  let db = openFile(path, tagzEnv(1, true));
  wantOK(db, "INSERT INTO g VALUES (3, 'c d')");
  db.close();

  db = openFile(path, tagzEnv(2, true));
  try {
    assert.deepEqual(ids(db, "SELECT id FROM g WHERE v && 'c' ORDER BY id"), [2n, 3n]);
    const plan = planText(db, "EXPLAIN SELECT id FROM g WHERE v && 'c'");
    assert.ok(!plan.includes("GIN bound"), `a stale index was read: ${plan}`);
    wantCode(db, "INSERT INTO g VALUES (4, 'e')", "XX002");
    const r = db.integrityCheck("main", { level: "full" });
    assert.ok(
      r.skipped.some((s) => s.object === "g_v" && s.reason === "missing_host_type"),
      `integrity skipped ${JSON.stringify(r.skipped)}, want g_v missing_host_type`,
    );
    wantOK(db, "REINDEX INDEX g_v");
    wantOK(db, "INSERT INTO g VALUES (4, 'e c')");
    assert.deepEqual(ids(db, "SELECT id FROM g WHERE v && 'c' ORDER BY id"), [2n, 3n, 4n]);
  } finally {
    db.close();
  }

  db = openFile(path, tagzEnv(2, false));
  try {
    assert.deepEqual(ids(db, "SELECT id FROM g WHERE v && 'e' ORDER BY id"), [4n]);
    wantCode(db, "INSERT INTO g VALUES (5, 'f')", "XX002");
  } finally {
    db.close();
  }
});
