// Host GiST opclass dependencies (spec/design/builtin-registration.md §7 step 7c, format v86): the
// parts the corpus cannot reach (CLAUDE.md §7) — a file reopened under another registry. A GiST index
// keying an integer-class type's opclass records the opclass's name, component and version; the same
// registration reads and writes through it, while another name, component or version makes the index
// stale: reads skip it (same rows, a full scan), a write that maintains it is XX002, integrityCheck
// skips it, and REINDEX rebuilds it under the current routines and records them. The SQL behavior is
// spec/conformance/suites/types/host_int_gist_opclass_jed.test. Mirrors
// impl/go/host_opclass_deps_test.go.

import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";
import {
  createDatabase,
  type Database,
  EngineError,
  Environment,
  hostIntValue,
  type HostGistOpclassSpec,
  type HostGistOrder,
  type HostGistPredicate,
  hostValue,
  openDatabase,
} from "../src/lib.ts";
import { boolValue, float64Value, render, type Value } from "../src/value.ts";
import { specPath } from "./tomlmini.ts";
import { queryOutcome } from "./util.ts";

const BAND_COMPONENT = "com.example/band";

function bandFloor(v: bigint): bigint {
  const q = v / 10n;
  return v % 10n < 0n ? q - 1n : q;
}

// bandKey decodes an int64 key image (big-endian, sign bit flipped).
function bandKey(k: Uint8Array): bigint {
  let u = 0n;
  for (let i = 0; i < 8; i++) u = (u << 8n) | BigInt(k[i]!);
  return BigInt.asIntN(64, u ^ (1n << 63n));
}

function lessBytes(a: Uint8Array, b: Uint8Array): boolean {
  const n = Math.min(a.length, b.length);
  for (let i = 0; i < n; i++) if (a[i] !== b[i]) return a[i]! < b[i]!;
  return a.length < b.length;
}

function intOf(v: Value): bigint {
  if (v.kind === "int") return v.int;
  if (v.kind === "host" && v.int !== undefined) return v.int;
  throw new Error(`expected an integer, got ${v.kind}`);
}

// bandEnv registers band (an int64-class type, component BAND_COMPONENT v1) with the operator
// `band ~= i64` (floor(v / 10) = q) and its GiST opclass name at opComponent/opVersion (undefined:
// the type's own identity).
function bandEnv(name: string, opComponent?: string, opVersion?: number): Environment {
  return Environment.builder()
    .registerType({
      name: "band",
      componentId: BAND_COMPONENT,
      class: "int64",
      input: (s: string): bigint => BigInt(s),
      output: (v: bigint): string => v.toString(),
    })
    .registerFunction({
      name: "band_has",
      argTypes: ["band", "i64"],
      result: "bool",
      kernel: (_ctx, args) => boolValue(bandFloor(intOf(args[0]!)) === intOf(args[1]!)),
      volatility: "immutable",
      componentId: BAND_COMPONENT,
    })
    .registerOperator({ symbol: "~=", function: "band_has", left: "band", right: "i64" })
    .registerGistOpclass("band", {
      name,
      operators: [{ symbol: "~=", right: "i64" }],
      leafKey: (k) => {
        const out = new Uint8Array(k.length * 2);
        out.set(k, 0);
        out.set(k, k.length);
        return out;
      },
      union: (a, c) => {
        let lo = a.subarray(0, 8);
        let hi = a.subarray(8);
        if (lessBytes(c.subarray(0, 8), lo)) lo = c.subarray(0, 8);
        if (lessBytes(hi, c.subarray(8))) hi = c.subarray(8);
        const out = new Uint8Array(16);
        out.set(lo, 0);
        out.set(hi, 8);
        return out;
      },
      consistent: (bound, _symbol, q) => {
        const band = intOf(q);
        return (
          bandFloor(bandKey(bound.subarray(0, 8))) <= band &&
          band <= bandFloor(bandKey(bound.subarray(8)))
        );
      },
      ...(opComponent !== undefined ? { componentId: opComponent } : {}),
      ...(opVersion !== undefined ? { version: opVersion } : {}),
    })
    .build();
}

const scratch = mkdtempSync(join(tmpdir(), "jed-opclass-deps-"));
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

// createBandFile writes a table b over band with a GiST index b_v, rows 1–3 and filler 100 … 399.
function createBandFile(name: string): string {
  return createFile(name, bandEnv("band_ops"), [
    "CREATE TABLE b (id i64 PRIMARY KEY, v band)",
    "INSERT INTO b VALUES (1, '12'), (2, '-3'), (3, '19')",
    "INSERT INTO b SELECT i, (i * 7)::text::band FROM generate_series(100, 399) AS s(i)",
    "CREATE INDEX b_v ON b USING gist (v)",
  ]);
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

// plan is EXPLAIN's text for sql.
function plan(db: Database, sql: string): string {
  const o = queryOutcome(db, `EXPLAIN ${sql}`);
  if (o.kind !== "query") throw new Error(`expected a query result for EXPLAIN ${sql}`);
  return o.rows.map((r) => r.map((v) => render(v)).join(" ")).join(" ");
}

const BAND_QUERY = "SELECT id FROM b WHERE v ~= 1 ORDER BY id";

test("opclass dependencies reopen with a matching registry", () => {
  // The type's own identity, spelled out, is the same recorded opclass.
  const db = openFile(createBandFile("opclass_match.jed"), bandEnv("band_ops", BAND_COMPONENT));
  try {
    assert.match(plan(db, BAND_QUERY), /GiST bound: using b_v/);
    wantOK(db, "INSERT INTO b VALUES (4, '15')");
    assert.deepEqual(ints(db, BAND_QUERY), [1n, 3n, 4n]);
    const r = db.integrityCheck("main", { level: "full" });
    assert.deepEqual([r.findings, r.skipped], [[], []]);
  } finally {
    db.close();
  }
});

for (const [name, env] of [
  ["version", () => bandEnv("band_ops", undefined, 2)],
  ["component", () => bandEnv("band_ops", "org.other/band")],
  ["name", () => bandEnv("band_ops2")],
] as const) {
  test(`opclass dependencies reopen with a different ${name}`, () => {
    const db = openFile(createBandFile(`opclass_stale_${name}.jed`), env());
    try {
      // Reads skip the stale index and answer the same rows.
      assert.doesNotMatch(plan(db, BAND_QUERY), /GiST/);
      assert.deepEqual(ints(db, BAND_QUERY), [1n, 3n]);
      // Every write that maintains it is refused.
      wantCode(db, "INSERT INTO b VALUES (4, '15')", "XX002");
      wantCode(db, "UPDATE b SET v = '16' WHERE id = 1", "XX002");
      wantCode(db, "DELETE FROM b WHERE id = 1", "XX002");
      if (name === "name") wantCode(db, "REINDEX INDEX b_v", "42704");
      const r = db.integrityCheck("main", { level: "full" });
      assert.ok(
        r.skipped.some((s) => s.object === "b_v" && s.reason === "missing_host_type"),
        `integrity skipped ${JSON.stringify(r.skipped)}, want b_v missing_host_type`,
      );
    } finally {
      db.close();
    }
  });
}

// REINDEX rebuilds the index under the current opclass and records it, after which the old
// registration is the stale one.
test("REINDEX re-records an index's opclass dependencies", () => {
  const path = createBandFile("opclass_rebuild.jed");
  let db = openFile(path, bandEnv("band_ops", undefined, 2));
  wantOK(db, "REINDEX INDEX b_v");
  wantOK(db, "INSERT INTO b VALUES (4, '15')");
  assert.match(plan(db, BAND_QUERY), /GiST bound: using b_v/);
  db.close();
  db = openFile(path, bandEnv("band_ops", undefined, 2));
  wantOK(db, "INSERT INTO b VALUES (5, '11')");
  assert.deepEqual(ints(db, BAND_QUERY), [1n, 3n, 4n, 5n]);
  db.close();
  db = openFile(path, bandEnv("band_ops"));
  try {
    wantCode(db, "INSERT INTO b VALUES (6, '1')", "XX002");
  } finally {
    db.close();
  }
});

function equalityClass(version = 1): HostGistOpclassSpec {
  return {
    name: "band_eq",
    version,
    operators: [{ symbol: "=", right: "band" }],
    leafKey: (key) => Uint8Array.of(version, ...key),
    union: (a, b) => {
      assert.equal(a[0], version);
      assert.equal(b[0], version);
      return Uint8Array.of(version);
    },
    consistent: (bound, _symbol, q) => {
      assert.equal(bound[0], version);
      return bound.length === 1 || bandKey(bound.subarray(1)) === intOf(q);
    },
  };
}

test("GiST predicate registration checks the function and each key position", () => {
  const b = bandEnv("band_ops").toBuilder();
  const args = ["band", "i64"];
  const pred: HostGistPredicate = {
    name: "band_has",
    args,
    indexedArgs: [0],
    prepare: () => null,
  };
  const fn = {
    argTypes: args,
    result: "bool",
    kernel: () => boolValue(true),
    volatility: "immutable" as const,
  };
  b.registerFunction({ ...fn, name: "band_stable", volatility: "stable" });
  b.registerFunction({ ...fn, name: "band_loose", strict: false });
  b.registerFunction({ ...fn, name: "band_value", result: "i64" });
  b.component("other", (c) => c.registerFunction({ ...fn, name: "other_has" }));
  const add = (...predicateBounds: HostGistPredicate[]) =>
    b.registerNamedGistOpclass("band", { ...equalityClass(), predicateBounds });
  const state = (code: string) => (e: unknown) => e instanceof EngineError && e.code() === code;
  assert.throws(() => add({ ...pred, args: ["band", "f64"] }), state("42883"));
  assert.throws(() => add({ ...pred, name: "other_has" }), state("42501"));
  for (const name of ["band_stable", "band_loose", "band_value"]) {
    assert.throws(() => add({ ...pred, name }), state("22023"));
  }
  for (const indexedArgs of [[], [0, 0], [1], [-1], [2], [0.5]]) {
    assert.throws(() => add({ ...pred, indexedArgs }), state("22023"));
  }
  // Invalid JavaScript calls can also omit a required field.
  const missing = { ...pred, prepare: undefined } as unknown as HostGistPredicate;
  assert.throws(() => add(missing), state("22023"));
  assert.throws(() => add(pred, pred), state("22023"));
  add(pred);
});

test("GiST predicates prepare a typed probe once and may decline to prune", () => {
  const b = bandEnv("band_ops").toBuilder();
  const args = ["band", "f64"];
  let probes = 0;
  b.registerFunction({
    name: "band_has",
    argTypes: args,
    result: "bool",
    kernel: (_ctx, a) => boolValue(a[1]!.kind === "f64" && Number(intOf(a[0]!)) === a[1]!.value),
    volatility: "immutable",
  });
  b.registerNamedGistOpclass("band", {
    ...equalityClass(),
    predicateBounds: [
      {
        name: "band_has",
        args,
        indexedArgs: [0],
        prepare: (pos, values) => {
          probes++;
          assert.equal(pos, 0);
          assert.equal(values.length, 1);
          assert.equal(values[0]!.kind, "f64");
          return null;
        },
      },
    ],
  });
  const env = b.build().toBuilder().build();
  const path = createFile("predicate_gist.jed", env, [
    "CREATE TABLE b (id i64 PRIMARY KEY, v band)",
    "INSERT INTO b SELECT i, i::text::band FROM generate_series(1,300) s(i)",
    "CREATE INDEX b_v ON b USING gist (v band_eq)",
  ]);
  const db = openFile(path, env);
  try {
    assert.deepEqual(ints(db, "SELECT id FROM b WHERE band_has(v, 12::f32)"), [12n]);
    assert.equal(probes, 1);
    assert.deepEqual(ints(db, "SELECT id FROM b WHERE band_has(v, NULL::f64)"), []);
    assert.deepEqual(ints(db, "SELECT count(*) FROM b WHERE band_has(v, 12::i64)"), [10n]);
    assert.equal(probes, 1);
    // Two non-NULL outer rows require two fresh preparations with the widened value.
    db.execute("CREATE TABLE p (r f32)");
    db.execute("INSERT INTO p VALUES (12), (NULL), (24)");
    assert.deepEqual(ints(db, "SELECT count(b.id) FROM p LEFT JOIN b ON band_has(b.v, p.r)"), [2n]);
    assert.equal(probes, 3);
  } finally {
    db.close();
  }
});

test("GiST distance ordering validates the exact overload and prepares the converted probe", () => {
  const b = bandEnv("band_ops").toBuilder();
  const distance = {
    name: "band_distance",
    argTypes: ["band", "f64"],
    result: "f64",
    kernel: (_ctx: unknown, args: Value[]) => {
      const probe = args[1]!;
      assert.ok(probe.kind === "f64");
      return float64Value(Math.abs(Number(intOf(args[0]!)) - probe.value));
    },
    volatility: "immutable" as const,
  };
  b.registerFunction(distance);
  b.registerFunction({ ...distance, name: "band_stable", volatility: "stable" });
  b.registerFunction({ ...distance, name: "band_loose", strict: false });
  b.component("other", (c) => c.registerFunction({ ...distance, name: "other_distance" }));
  for (const [symbol, fn] of [
    ["<->", "band_distance"],
    ["<#>", "band_stable"],
    ["<~>", "band_loose"],
    ["<%>", "other_distance"],
  ]) {
    b.registerOperator({ symbol, left: "band", right: "f64", function: fn });
  }

  const probes: number[] = [];
  const order: HostGistOrder = {
    symbol: "<->",
    right: "f64",
    prepare: (probe) => {
      assert.ok(probe.kind === "f64");
      probes.push(probe.value);
      return () => NaN;
    },
  };
  const add = (...ordering: HostGistOrder[]) =>
    b.registerNamedGistOpclass("band", {
      name: "distance_only",
      union: () => Uint8Array.of(0),
      ordering,
    });
  const state = (code: string) => (e: unknown) => e instanceof EngineError && e.code() === code;
  assert.throws(() => add({ ...order, right: "i64" }), state("42883"));
  assert.throws(() => add({ ...order, symbol: "<%>" }), state("42501"));
  assert.throws(() => add({ ...order, symbol: "<#>" }), state("22023"));
  assert.throws(() => add({ ...order, symbol: "<~>" }), state("22023"));
  assert.throws(() => add({ ...order, symbol: "~=", right: "i64" }), state("22023"));
  assert.throws(
    () => add({ ...order, prepare: undefined } as unknown as HostGistOrder),
    state("22023"),
  );
  assert.throws(() => add(order, order), state("22023"));
  // Commuted probes must pick the callback of the declared array element type.
  const prepared: string[] = [];
  const arrayOrder = (right: string): HostGistOrder => {
    for (const [i, argTypes] of [
      ["band", right],
      [right, "band"],
    ].entries()) {
      b.registerFunction({
        ...distance,
        argTypes,
        kernel: (_ctx, args) => float64Value(Number(intOf(args[i]!))),
      });
      b.registerOperator({
        symbol: "<->",
        function: distance.name,
        left: argTypes[0]!,
        right: argTypes[1]!,
        commutator: i === 1 ? "<->" : undefined,
      });
    }
    return {
      symbol: "<->",
      right,
      prepare: () => {
        prepared.push(right);
        return () => NaN;
      },
    };
  };
  add(order, arrayOrder("text[]"), arrayOrder("i64[]"));
  const env = b.build().toBuilder().build();
  const path = createFile("distance_gist.jed", env, [
    "CREATE TABLE b (id i64 PRIMARY KEY, v band)",
    "INSERT INTO b SELECT i, i::text::band FROM generate_series(1,12) s(i)",
    "CREATE INDEX b_v ON b USING gist (v distance_only)",
  ]);
  const db = openFile(path, env);
  try {
    assert.deepEqual(ints(db, "SELECT id FROM b ORDER BY v <-> 9::f32 LIMIT 2"), [9n, 8n]);
    assert.deepEqual(ints(db, "SELECT id FROM b ORDER BY v <-> NULL::f64 LIMIT 1"), [1n]);
    assert.deepEqual(probes, [9]);
    assert.deepEqual(ints(db, "SELECT id FROM b ORDER BY '{3}'::i64[] <-> v LIMIT 1"), [1n]);
    assert.deepEqual(prepared, ["i64[]"]);
  } finally {
    db.close();
  }
});

test("named GiST classes require an owned default and unique names", () => {
  const state = (code: string) => (e: unknown) => e instanceof EngineError && e.code() === code;
  const b = Environment.builder().registerType({
    name: "band",
    componentId: BAND_COMPONENT,
    class: "int64",
    input: (s: string): bigint => BigInt(s),
    output: (v: bigint): string => v.toString(),
  });
  const add = () => b.registerNamedGistOpclass("band", equalityClass());
  assert.throws(add, state("42704"));
  const def = { ...equalityClass(), name: "band_ops" };
  b.registerGistOpclass("band", def);
  assert.throws(() => b.component("other", add), state("42501"));
  assert.throws(() => b.registerNamedGistOpclass("band", def), state("42710"));
  assert.throws(() => b.registerNamedGistOpclass("band", { ...def, name: "" }), state("42602"));
  add();
  assert.throws(add, state("42710"));
});

test("a named class is pinned by key position across builds, reopen and REINDEX", () => {
  const b = bandEnv("band_ops").toBuilder();
  const original = b.build();
  const env = b.registerNamedGistOpclass("band", equalityClass()).build().toBuilder().build();
  const path = createFile("named_gist.jed", env, [
    "CREATE TABLE b (id i64 PRIMARY KEY, v band)",
    "INSERT INTO b SELECT i, i::text::band FROM generate_series(1,300) s(i)",
    "CREATE INDEX b_eq ON b USING gist(v band_eq)",
    "CREATE INDEX b_v ON b USING gist(v)",
    "CREATE TABLE empty_b (id i64 PRIMARY KEY, n i32, v band)",
    "CREATE INDEX both ON empty_b USING gist(v, n, v band_eq)",
    "CREATE TABLE x (v band, n i32, CONSTRAINT x_eq EXCLUDE USING gist (v band_eq WITH =, n WITH =))",
  ]);
  const query = "SELECT id FROM b WHERE v = '12'::band";
  let db = openFile(path, original);
  try {
    assert.doesNotMatch(plan(db, query), /GiST/);
    assert.match(plan(db, BAND_QUERY), /GiST bound: using b_v/);
    assert.deepEqual(ints(db, query), [12n]);
    wantCode(db, "INSERT INTO b VALUES (301, '12')", "XX002");
    wantCode(db, "REINDEX INDEX both", "42704");
    wantCode(db, "ALTER TABLE empty_b ALTER COLUMN n TYPE i64", "42704");
    assert.ok(
      db.integrityCheck("main", { level: "full" }).skipped.some((s) => s.object === "b_eq"),
    );
  } finally {
    db.close();
  }
  const changed = original.toBuilder().registerNamedGistOpclass("band", {
    ...equalityClass(2),
    operators: [],
  });
  db = openFile(path, changed.build());
  try {
    wantCode(db, "REINDEX INDEX x_eq", "42809");
    wantCode(db, "ALTER TABLE x ALTER COLUMN n TYPE i64", "42809");
  } finally {
    db.close();
  }
  const next = original.toBuilder().registerNamedGistOpclass("band", equalityClass(2)).build();
  db = openFile(path, next);
  try {
    assert.doesNotMatch(plan(db, query), /GiST/);
    wantOK(db, "REINDEX TABLE b");
    wantOK(db, "REINDEX INDEX both");
    wantOK(db, "REINDEX INDEX x_eq");
    assert.match(plan(db, query), /GiST bound: using b_eq/);
    wantOK(db, "INSERT INTO b VALUES (301, '12')");
  } finally {
    db.close();
  }
  db = openFile(path, next);
  try {
    assert.deepEqual(ints(db, query + " ORDER BY id"), [12n, 301n]);
    wantOK(db, "INSERT INTO empty_b VALUES (1, 1, '12')");
    const r = db.integrityCheck("main", { level: "full" });
    assert.deepEqual([r.findings, r.skipped], [[], []]);
  } finally {
    db.close();
  }
});

// The table itself never uses band. Its expression descriptors and dependencies must
// suffice to open and inspect the file even with no registrations.
test("functional GiST keys pin their function, result type and named class", () => {
  const registry = (fn: number, op: number): Environment => {
    const b = bandEnv("band_ops").toBuilder();
    if (op) b.registerNamedGistOpclass("band", equalityClass(op));
    if (fn)
      b.registerFunction({
        name: "bucket",
        componentId: BAND_COMPONENT,
        semanticVersion: fn,
        volatility: "immutable",
        argTypes: ["i64"],
        result: "band",
        kernel: (_ctx, args) => hostIntValue("band", intOf(args[0]!) + BigInt(fn)),
      });
    return b.build();
  };
  const path = createFile("gist_expr.jed", registry(1, 1), [
    "CREATE TABLE t (id i64 PRIMARY KEY, v i64)",
    "INSERT INTO t SELECT i, i FROM generate_series(1,300) s(i)",
    "CREATE INDEX projected ON t USING gist (bucket(v) band_eq, v)",
  ]);
  const sql = "SELECT id FROM t WHERE bucket(v) = '14'::band AND v = 12";
  const insert = "INSERT INTO t VALUES (301, 15)";
  let db = openFile(path, Environment.builder().build());
  try {
    assert.deepEqual(ints(db, "SELECT count(*) FROM t"), [300n]);
    assert.ok(
      db.integrityCheck("main", { level: "full" }).skipped.some((s) => s.object === "projected"),
    );
    wantCode(db, insert, "XX002");
  } finally {
    db.close();
  }
  for (const [fn, op, code] of [
    [0, 1, "42883"],
    [1, 0, "42704"],
  ] as const) {
    db = openFile(path, registry(fn, op));
    try {
      wantCode(db, insert, op ? "42883" : "XX002");
      wantCode(db, "REINDEX INDEX projected", code);
    } finally {
      db.close();
    }
  }
  for (const env of [registry(2, 1), registry(1, 2)]) {
    db = openFile(path, env);
    try {
      assert.doesNotMatch(plan(db, sql), /GiST/);
      wantCode(db, insert, "XX002");
    } finally {
      db.close();
    }
  }
  db = openFile(path, registry(2, 2));
  try {
    wantOK(db, "REINDEX INDEX projected");
    wantOK(db, insert);
  } finally {
    db.close();
  }
  db = openFile(path, registry(2, 2));
  try {
    assert.match(plan(db, sql), /GiST bound: using projected/);
    assert.deepEqual(ints(db, sql), [12n]);
    const report = db.integrityCheck("main", { level: "full" });
    assert.deepEqual([report.skipped, report.findings], [[], []]);
  } finally {
    db.close();
  }
});

// A zero version omits the registration. Only the variable-width type can
// opt out of comparison, so its expression keys require host GiST bounds.
function labelEnv(fixed: boolean, type: number, fn: number, op: number, tz: boolean): Environment {
  const b = Environment.builder();
  if (tz) b.loadTimeZoneData(new Uint8Array(readFileSync(specPath("tz/fixtures/tzdata.jtz"))));
  if (type === 0) return b.build();
  const encoder = new TextEncoder();
  const decoder = new TextDecoder();
  b.registerType({
    name: "label",
    componentId: "test/label",
    version: type,
    class: fixed ? "bytes(1)" : "varbytes",
    comparable: fixed,
    input: (s: string) => encoder.encode(s),
    output: (v: Uint8Array) => decoder.decode(v),
  });
  if (fn)
    b.registerFunction({
      name: "as_label",
      argTypes: ["text"],
      result: "label",
      volatility: "immutable",
      componentId: "test/as_label",
      semanticVersion: fn,
      kernel: (_, args) => hostValue("label", encoder.encode(render(args[0]!))),
    });
  if (op)
    b.registerGistOpclass("label", {
      name: "label_ops",
      version: op,
      union: () => new Uint8Array(),
      consistent: () => true,
    });
  return b.build();
}

test("GiST expression dependencies survive reopen, rebuild and drop", () => {
  const original = labelEnv(false, 1, 1, 1, true);
  const path = createFile("dependencies.jed", original, [
    "CREATE TABLE t(id i32 PRIMARY KEY, raw text, stamp timestamptz)",
    "INSERT INTO t SELECT i,i::text,NULL FROM generate_series(1,30) i",
    "CREATE INDEX projected ON t USING gist(id,as_label(raw),as_label(raw) label_ops) WHERE raw IS NOT NULL AND (stamp AT TIME ZONE 'America/New_York') IS NULL",
  ]);
  const check = (db: Database, reason?: string) => {
    const report = db.integrityCheck("main", { level: "full" });
    assert.deepEqual(report.findings, []);
    assert.deepEqual(report.skipped, reason ? [{ object: "projected", reason }] : []);
  };
  let db = openFile(path, original);
  try {
    check(db);
  } finally {
    db.close();
  }
  const insert = "INSERT INTO t VALUES (31,'31',NULL)";
  const cases = readFileSync(specPath("conformance/storage/gist_dependencies.tsv"), "utf8");
  for (const line of cases.split("\n")) {
    if (line === "" || line.startsWith("#")) continue;
    const [type, fn, op, tz, reason, code] = line.split("\t");
    assert.ok(reason && code, line);
    db = openFile(path, labelEnv(false, Number(type), Number(fn), Number(op), tz === "1"));
    try {
      assert.deepEqual(ints(db, "SELECT count(*) FROM t"), [30n], line);
      check(db, reason);
      wantCode(db, insert, code);
    } finally {
      db.close();
    }
  }
  const current = labelEnv(false, 1, 2, 2, true);
  db = openFile(path, current);
  try {
    wantOK(db, "REINDEX INDEX projected");
    wantOK(db, "UPDATE t SET raw=NULL WHERE id=2");
    wantOK(db, "DELETE FROM t WHERE id=3");
    wantOK(db, insert);
    check(db);
  } finally {
    db.close();
  }
  db = openFile(path, current);
  try {
    check(db);
    wantOK(db, "DROP INDEX projected");
  } finally {
    db.close();
  }
  db = openFile(path, Environment.builder().build());
  try {
    wantOK(db, "INSERT INTO t VALUES (32,'32',NULL)");
    check(db);
  } finally {
    db.close();
  }
});

test("adding a GiST class changes stored type identity before any index exists", () => {
  for (const fixed of [false, true]) {
    const original = labelEnv(fixed, 1, 1, 0, false);
    const path = createFile(`labels-${fixed}.jed`, original, [
      "CREATE TABLE t(raw text, k label GENERATED ALWAYS AS (as_label(raw)) STORED)",
      "INSERT INTO t(raw) VALUES ('a')",
    ]);
    let db = openFile(path, labelEnv(fixed, 1, 1, 1, false));
    try {
      wantCode(db, "SELECT k FROM t", "XX002");
      wantCode(db, "CREATE INDEX labels ON t USING gist(k)", "XX002");
    } finally {
      db.close();
    }
    db = openFile(path, original);
    try {
      wantOK(db, "SELECT k FROM t");
    } finally {
      db.close();
    }
  }
});

test("a scalar GiST expression detects a changed host type even without a host class", () => {
  const registry = (version: number, changedResult = false) =>
    Environment.builder()
      .registerType({
        name: "slot",
        version,
        componentId: BAND_COMPONENT,
        class: "int64",
        input: (s: string) => BigInt(s),
        output: (v: bigint) => v.toString(),
      })
      .registerFunction({
        name: "as_slot",
        componentId: BAND_COMPONENT,
        volatility: "immutable",
        argTypes: ["i64"],
        result: changedResult ? "i64" : "slot",
        kernel: (_ctx, args) => (changedResult ? args[0]! : hostIntValue("slot", intOf(args[0]!))),
      })
      .build();
  const path = createFile("gist_expr_scalar.jed", registry(1), [
    "CREATE TABLE t (id i64 PRIMARY KEY)",
    "INSERT INTO t SELECT i FROM generate_series(1,300) s(i)",
    "CREATE INDEX projected ON t USING gist (as_slot(id))",
  ]);
  for (const [version, changed, code] of [
    [2, false, "XX002"],
    [2, true, "XX002"],
    [1, true, "0A000"],
  ] as const) {
    const db = openFile(path, registry(version, changed));
    try {
      const sql = "SELECT id FROM t WHERE as_slot(id) = " + (changed ? "14" : "'14'::slot");
      assert.doesNotMatch(plan(db, sql), /GiST/);
      assert.deepEqual(ints(db, sql), [14n]);
      wantCode(db, "INSERT INTO t VALUES (301)", code);
      wantCode(db, "REINDEX INDEX projected", code);
    } finally {
      db.close();
    }
  }
});

// A bool-class type may register an opclass too: its routines see the one key byte.
test("a bool-class opclass sees the one key byte", () => {
  const seen: Uint8Array[] = [];
  const env = (): Environment =>
    Environment.builder()
      .registerType({
        name: "yes",
        componentId: "com.example/yes",
        class: "bool",
        input: (s: string): boolean => s === "true",
        output: (v: boolean): string => String(v),
      })
      .registerFunction({
        name: "yes_is",
        argTypes: ["yes", "bool"],
        result: "bool",
        kernel: (_ctx, args) => {
          const a = args[0]!;
          const b = args[1]!;
          return boolValue(a.kind === "host" && b.kind === "bool" && a.bool === b.value);
        },
        volatility: "immutable",
        componentId: "com.example/yes",
      })
      .registerOperator({ symbol: "~=", function: "yes_is", left: "yes", right: "bool" })
      .registerGistOpclass("yes", {
        name: "yes_ops",
        operators: [{ symbol: "~=", right: "bool" }],
        // A bound is a bitset of the values under it: bit k for the key byte k (0 false, 1 true).
        leafKey: (k) => {
          seen.push(k.slice());
          return Uint8Array.of(1 << (k[0]! & 1));
        },
        union: (a, c) => Uint8Array.of(a[0]! | c[0]!),
        consistent: (bound, _symbol, q) => {
          const bit = q.kind === "bool" && q.value ? 2 : 1;
          return (bound[0]! & bit) !== 0;
        },
      })
      .build();
  const path = createFile("opclass_bool.jed", env(), [
    "CREATE TABLE y (id i64 PRIMARY KEY, v yes)",
    "INSERT INTO y VALUES (1, 'true'), (2, 'false'), (3, 'true')",
    "CREATE INDEX y_v ON y USING gist (v)",
  ]);
  const db = openFile(path, env());
  try {
    assert.deepEqual(ints(db, "SELECT id FROM y WHERE v ~= true ORDER BY id"), [1n, 3n]);
  } finally {
    db.close();
  }
  assert.ok(seen.length > 0, "leafKey never called");
  for (const k of seen) {
    assert.ok(
      k.length === 1 && k[0]! <= 1,
      `leafKey saw ${Array.from(k)}, want one key byte 0 or 1`,
    );
  }
});
