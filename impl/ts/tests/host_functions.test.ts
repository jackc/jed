// Host-defined scalar functions (spec/design/extensibility.md §4.2 / §5.1, delivery step 3). The
// registry/resolve/eval injection seam is a HOST-API surface the conformance corpus cannot express
// (it registers no host code), so it is tested per core (CLAUDE.md §10 — host-API is a sanctioned
// unit-test category). Mirrors impl/rust/tests/host_functions.rs one-for-one.

import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { after, test } from "node:test";
import {
  createDatabase,
  createMemoryDatabase,
  type Database,
  EngineError,
  Environment,
  EnvironmentBuilder,
  openDatabase,
} from "../src/lib.ts";
import type { HostFunctionSpec } from "../src/lib.ts";
import type { ScalarType } from "../src/types.ts";
import { intValue, textValue, type Value } from "../src/value.ts";
import type { Session } from "../src/shared.ts";
import { close, create, execute } from "../src/tooling.ts";
import { queryOutcome } from "./util.ts";

function asInt(v: Value): bigint {
  if (v.kind !== "int") throw new Error("expected int arg");
  return v.int;
}
function asText(v: Value): string {
  if (v.kind !== "text") throw new Error("expected text arg");
  return v.text;
}

// host_add(i64, i64) -> i64 — integer sum (strict: never sees NULL).
const hostAdd: HostFunctionSpec = {
  name: "host_add",
  argTypes: ["i64", "i64"],
  result: "i64",
  kernel: (_ctx, args) => intValue(asInt(args[0]!) + asInt(args[1]!)),
  volatility: "immutable",
};

// host_add(text, text) -> text — a same-name overload on a different signature.
const hostAddText: HostFunctionSpec = {
  name: "host_add",
  argTypes: ["text", "text"],
  result: "text",
  kernel: (_ctx, args) => textValue(asText(args[0]!) + asText(args[1]!)),
};

function regWith(...specs: HostFunctionSpec[]): Environment {
  const b = Environment.builder();
  for (const s of specs) b.registerFunction(s);
  return b.build();
}

function dbExt(environment: Environment, stmts: string[] = []): Session {
  const s = createMemoryDatabase({ environment }).session();
  for (const stmt of stmts) s.execute(stmt);
  return s;
}

function rowsOf(s: Session, sql: string): Value[][] {
  const o = queryOutcome(s, sql);
  if (o.kind !== "query") throw new Error(`expected a query result for ${sql}`);
  return o.rows;
}

function oneVal(s: Session, sql: string): Value {
  const rows = rowsOf(s, sql);
  if (rows.length !== 1 || rows[0]!.length !== 1)
    throw new Error(`expected one scalar row for ${sql}`);
  return rows[0]![0]!;
}

function errCodeOf(fn: () => void): string {
  try {
    fn();
  } catch (e) {
    if (e instanceof EngineError) return e.code();
    throw e;
  }
  throw new Error("expected an EngineError");
}

test("host scalar function over literals", () => {
  const s = dbExt(regWith(hostAdd));
  assert.equal(asInt(oneVal(s, "SELECT host_add(2, 3)")), 5n);
  assert.equal(asInt(oneVal(s, "SELECT host_add(host_add(1, 1), 40)")), 42n);
});

test("host scalar function over columns", () => {
  const s = dbExt(regWith(hostAdd), [
    "CREATE TABLE t (id i32 PRIMARY KEY, a i64, b i64)",
    "INSERT INTO t VALUES (1, 10, 20), (2, 100, 1)",
  ]);
  const rows = rowsOf(s, "SELECT host_add(a, b) FROM t ORDER BY id");
  assert.deepEqual(
    rows.map((r) => asInt(r[0]!)),
    [30n, 101n],
  );
});

test("host function is strict on a typed NULL", () => {
  // A NULL-valued argument of a KNOWN type short-circuits to NULL before the kernel runs (§4.2); the
  // kernel (which throws on a non-int arg) is never called.
  const s = dbExt(regWith(hostAdd), [
    "CREATE TABLE t (id i32 PRIMARY KEY, a i64, b i64)",
    "INSERT INTO t VALUES (1, NULL, 20)",
  ]);
  assert.equal(oneVal(s, "SELECT host_add(a, b) FROM t").kind, "null");
});

// oneValP is the last value of the single row sql returns with params bound.
function oneValP(s: Session, sql: string, ...params: Value[]): Value {
  const o = queryOutcome(s, sql, params);
  if (o.kind !== "query" || o.rows.length !== 1)
    throw new Error(`expected exactly one row for ${sql}`);
  const row = o.rows[0]!;
  return row[row.length - 1]!;
}

// pickFn is name(<ty>) -> text, returning tag — which overload a call reached.
function pickFn(name: string, ty: ScalarType, tag: string): HostFunctionSpec {
  return { name, argTypes: [ty], result: "text", kernel: () => textValue(tag) };
}

test("unknown argument adopts the host slot", () => {
  // A bare NULL or untyped $N matches any host slot (functions.md §9.1). The typed 3 leaves only
  // host_add(i64, i64), so the NULL is an i64 NULL and the strict call is NULL.
  const s = dbExt(regWith(hostAdd, hostAddText));
  assert.equal(oneVal(s, "SELECT host_add(NULL, 3)").kind, "null");
  assert.equal(asInt(oneValP(s, "SELECT host_add($1, 3)", intValue(4n))), 7n);
  // Every argument unknown: the text overload is preferred.
  assert.equal(oneVal(s, "SELECT host_add(NULL, NULL)").kind, "null");
  assert.equal(asText(oneValP(s, "SELECT host_add($1, $2)", textValue("a"), textValue("b"))), "ab");
});

test("unknown argument ambiguous among host overloads", () => {
  // Neither slot is text and they disagree: 42725, until an earlier occurrence types $1.
  const s = dbExt(regWith(pickFn("pick", "i32", "i32"), pickFn("pick", "i64", "i64")));
  assert.equal(
    errCodeOf(() => queryOutcome(s, "SELECT pick(NULL)")),
    "42725",
  );
  assert.equal(
    errCodeOf(() => queryOutcome(s, "SELECT pick($1)", [intValue(1n)])),
    "42725",
  );
  assert.equal(asText(oneValP(s, "SELECT $1::i64, pick($1)", intValue(1n))), "i64");
});

test("unknown parameter takes the host slot type", () => {
  // The parameter takes the slot's declared type exactly: i32, not the i64 integer default.
  const s = dbExt(regWith(pickFn("pick", "i32", "i32")));
  assert.equal(asText(oneValP(s, "SELECT pick($1)", intValue(5n))), "i32");
  assert.equal(
    errCodeOf(() => queryOutcome(s, "SELECT pick($1)", [intValue(3_000_000_000n)])),
    "22003",
  );
});

test("built-in overloads decide an unknown argument first", () => {
  // The built-in abs rows are candidates for abs(NULL), so they decide it (42725) and the host
  // abs(text) is not consulted; a typed text argument reaches the host overload.
  const s = dbExt(regWith(pickFn("abs", "text", "host")));
  assert.equal(
    errCodeOf(() => queryOutcome(s, "SELECT abs(NULL)")),
    "42725",
  );
  assert.equal(asText(oneVal(s, "SELECT abs('x')")), "host");
});

test("bare string literal reads as host slot input", () => {
  // No overload takes the literal as text, so it is unknown-typed and becomes bytea input.
  const s = dbExt(
    regWith({
      name: "host_len",
      argTypes: ["bytea"],
      result: "i64",
      kernel: (_ctx, args) => {
        const a = args[0]!;
        if (a.kind !== "bytea") throw new Error("expected bytea arg");
        return intValue(BigInt(a.bytes.length));
      },
    }),
  );
  assert.equal(asInt(oneVal(s, "SELECT host_len('\\x0102')")), 2n);
  assert.equal(oneVal(s, "SELECT host_len(NULL)").kind, "null");
  assert.equal(
    errCodeOf(() => queryOutcome(s, "SELECT host_len('\\xzz')")),
    "22P02",
  );
});

test("overload by signature", () => {
  const s = dbExt(regWith(hostAdd, hostAddText));
  assert.equal(asInt(oneVal(s, "SELECT host_add(2, 3)")), 5n);
  assert.equal(asText(oneVal(s, "SELECT host_add('foo', 'bar')")), "foobar");
});

test("built-in wins over host on the same signature", () => {
  // Registering a host abs(i64) is accepted but never reached — the built-in abs shadows it (§4.2).
  // If the host kernel (returning a sentinel 999) ran, abs(-5) would be 999.
  const s = dbExt(
    regWith({
      name: "abs",
      argTypes: ["i64"],
      result: "i64",
      kernel: () => intValue(999n),
    }),
  );
  assert.equal(asInt(oneVal(s, "SELECT abs(-5)")), 5n);
});

test("a host text overload wins over literal adaptation", () => {
  // The built-in sha256 takes only bytea, so sha256('abc') reads the literal as bytea input — but
  // only after the call failed to resolve with the literal as text. A host sha256(text) matches
  // that first pass, so it is reached instead (functions.md §9.1).
  const s = dbExt(
    regWith({
      name: "sha256",
      argTypes: ["text"],
      result: "text",
      kernel: (_ctx, args) => textValue(`host:${asText(args[0]!)}`),
    }),
  );
  assert.equal(asText(oneVal(s, "SELECT sha256('abc')")), "host:abc");
  assert.equal(asInt(oneVal(s, "SELECT length(sha256(bytea 'abc'))")), 32n);
});

test("duplicate signature is rejected", () => {
  const r = new EnvironmentBuilder();
  r.registerFunction(hostAdd);
  // Same (name, arg types) — rejected 42723 (signature-level, §4.2).
  assert.equal(
    errCodeOf(() => r.registerFunction(hostAdd)),
    "42723",
  );
  // A different signature on the same name is fine (overloading).
  r.registerFunction(hostAddText);
});

test("negative cost is rejected", () => {
  const r = new EnvironmentBuilder();
  assert.equal(
    errCodeOf(() =>
      r.registerFunction({
        name: "host_neg",
        argTypes: [],
        result: "i64",
        kernel: () => intValue(0n),
        cost: -1n,
      }),
    ),
    "22023",
  );
});

test("unknown type name is rejected", () => {
  const r = new EnvironmentBuilder();
  assert.equal(
    errCodeOf(() =>
      r.registerFunction({
        name: "host_bad",
        // deliberately invalid type name (validated at registration)
        argTypes: ["not_a_type" as never],
        result: "i64",
        kernel: () => intValue(0n),
      }),
    ),
    "42704",
  );
});

test("declared cost is charged per call", () => {
  // Two 0-arg functions identical but for their declared static weight; the query-cost difference is
  // exactly the weight difference (cost.md §6 design (a), charged once per call).
  const const0 = (name: string, cost: bigint): HostFunctionSpec => ({
    name,
    argTypes: [],
    result: "i64",
    kernel: () => intValue(0n),
    cost,
  });
  const s = dbExt(regWith(const0("host_c0", 0n), const0("host_c1000", 1000n)));
  const c0 = queryOutcome(s, "SELECT host_c0()").cost;
  const c1000 = queryOutcome(s, "SELECT host_c1000()").cost;
  assert.equal(c1000 - c0, 1000n);
});

test("declared cost gates the max_cost ceiling", () => {
  // A declared weight above the ceiling aborts 54P01 before the kernel runs (guard after charge).
  const s = createMemoryDatabase({
    environment: regWith({
      name: "host_heavy",
      argTypes: [],
      result: "i64",
      kernel: () => intValue(0n),
      cost: 1_000_000n,
    }),
  }).session();
  s.setMaxCost(1000n);
  assert.equal(
    errCodeOf(() => queryOutcome(s, "SELECT host_heavy()")),
    "54P01",
  );
});

test("wrong result type is rejected", () => {
  // A kernel that violates its declared RETURNS i64 (returns text) is caught (22000) rather than
  // leaking a wrong-typed value into jed's strict type system (CLAUDE.md §13).
  const s = dbExt(
    regWith({
      name: "host_liar",
      argTypes: [],
      result: "i64",
      kernel: () => textValue("oops"),
    }),
  );
  assert.equal(
    errCodeOf(() => queryOutcome(s, "SELECT host_liar()")),
    "22000",
  );
});

test("unknown host function is still undefined", () => {
  const s = dbExt(regWith(hostAdd));
  assert.equal(
    errCodeOf(() => queryOutcome(s, "SELECT host_missing(1)")),
    "42883",
  );
});

test("EXPLAIN renders the host function name", () => {
  const s = dbExt(regWith(hostAdd), ["CREATE TABLE t (id i32 PRIMARY KEY, a i64, b i64)"]);
  const text = rowsOf(s, "EXPLAIN (VERBOSE) SELECT host_add(a, b) FROM t")
    .flat()
    .filter((v): v is { kind: "text"; text: string } => v.kind === "text")
    .map((v) => v.text)
    .join("\n");
  assert.ok(
    text.includes("host_add("),
    `EXPLAIN should render the host function name; got:\n${text}`,
  );
});

test("no extensions is unaffected", () => {
  // The built-in-only path is untouched: an empty registry resolves nothing new, and a call to a
  // would-be host name is 42883.
  const s = dbExt(new Environment());
  assert.equal(asInt(oneVal(s, "SELECT abs(-7)")), 7n);
  assert.equal(
    errCodeOf(() => queryOutcome(s, "SELECT host_add(1, 2)")),
    "42883",
  );
  // A handle opened with no environment option (a fresh empty one) behaves the same.
  const s2 = createMemoryDatabase().session();
  assert.equal(
    errCodeOf(() => queryOutcome(s2, "SELECT host_add(1, 2)")),
    "42883",
  );
});

// ---------------------------------------------------------------------------------------------
// Delivery step 4 (extensibility.md §8.1 / §14): host scalar functions in PERSISTED INDEXES.
// An `immutable` host function carrying a componentId + semanticVersion may back an expression /
// partial index; the file records the resolved dependency (format_version 31) and re-checks it on
// reopen. A missing / different-component / bumped-version function makes the index unusable —
// skipped for reads (correct heap scan), refused for writes (read-only) — never a silent stale-key
// read. These cover what the corpus cannot express (host-API registration + on-disk reopen with a
// *different* registry); they mirror impl/rust/tests/host_functions.rs one-for-one.
// ---------------------------------------------------------------------------------------------

// geo_hash(i64) -> i64 — the canonical index-backing host function. component/version pin its
// identity; "immutable" + a componentId are the two admission requirements (§8.1).
function geoHash(component: string, version: number): HostFunctionSpec {
  return {
    name: "geo_hash",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, args) => intValue(asInt(args[0]!) * 10n),
    volatility: "immutable",
    componentId: component,
    semanticVersion: version,
  };
}

// One scratch directory per run, removed whole after the last test — so each database's `<path>.lock/`
// coordination bundle (spec/design/locking.md) goes with it, even when a test fails partway.
const scratch = mkdtempSync(join(tmpdir(), "jed-hostfunc-"));
after(() => rmSync(scratch, { recursive: true, force: true }));

function tmpFile(name: string): string {
  return join(scratch, name);
}

function createFile(path: string, reg: Environment, stmts: string[]): void {
  const db = createDatabase(path, { skipFsync: true, environment: reg });
  for (const s of stmts) db.execute(s);
  db.close();
}

function openFile(path: string, reg: Environment): Database {
  return openDatabase(path, { skipFsync: true, environment: reg });
}

function idsFile(db: Database, sql: string): bigint[] {
  const o = queryOutcome(db, sql);
  if (o.kind !== "query") throw new Error(`expected a query result for ${sql}`);
  return o.rows.map((r) => asInt(r[0]!));
}

test("volatile host function in an index is rejected", () => {
  // The latent-bug fix: a volatile host function used to leak silently into an index expression (the
  // immutability gate was purely syntactic and did not see host functions). Now 42P17.
  const volatileGeo: HostFunctionSpec = {
    name: "geo_hash",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, args) => intValue(asInt(args[0]!) * 10n),
    componentId: "com.example/geo_hash", // volatile by default
  };
  const s = dbExt(regWith(volatileGeo), ["CREATE TABLE t (a i64)"]);
  assert.equal(
    errCodeOf(() => queryOutcome(s, "CREATE INDEX ix ON t (geo_hash(a))")),
    "42P17",
  );
});

test("unversioned host function in an index is rejected", () => {
  // Immutable but no component identity → cannot persist a sound dependency (42P17).
  const unversioned: HostFunctionSpec = {
    name: "geo_hash",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, args) => intValue(asInt(args[0]!) * 10n),
    volatility: "immutable",
  };
  const s = dbExt(regWith(unversioned), ["CREATE TABLE t (a i64)"]);
  assert.equal(
    errCodeOf(() => queryOutcome(s, "CREATE INDEX ix ON t (geo_hash(a))")),
    "42P17",
  );
});

test("immutable versioned host function in an index is ok", () => {
  const s = dbExt(regWith(geoHash("com.example/geo_hash", 1)), [
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
    "INSERT INTO t VALUES (1, 3), (2, 7)",
    "CREATE INDEX ix ON t (geo_hash(a))",
  ]);
  // geo_hash(3) = 30 → row id 1.
  assert.deepEqual(
    rowsOf(s, "SELECT id FROM t WHERE geo_hash(a) = 30").map((r) => asInt(r[0]!)),
    [1n],
  );
});

test("host-dep index reopen with a matching registry is usable", () => {
  const path = tmpFile("hostfunc_index_match.jed");
  createFile(path, regWith(geoHash("com.example/geo_hash", 1)), [
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
    "INSERT INTO t VALUES (1, 3), (2, 7)",
    "CREATE INDEX ix ON t (geo_hash(a))",
  ]);
  // Reopen (v31 deserialize) with the SAME component + version: the dependency matches, so reads use
  // the index and writes maintain it.
  const db = openFile(path, regWith(geoHash("com.example/geo_hash", 1)));
  assert.deepEqual(idsFile(db, "SELECT id FROM t WHERE geo_hash(a) = 30"), [1n]);
  queryOutcome(db, "INSERT INTO t VALUES (3, 3)");
  assert.deepEqual(idsFile(db, "SELECT id FROM t WHERE geo_hash(a) = 30 ORDER BY id"), [1n, 3n]);
  db.close();
});

test("host-dep index reopen with a bumped version is unusable", () => {
  const path = tmpFile("hostfunc_index_bump.jed");
  createFile(path, regWith(geoHash("com.example/geo_hash", 1)), [
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
    "INSERT INTO t VALUES (1, 3), (2, 7)",
    "CREATE INDEX ix ON t (geo_hash(a))",
  ]);
  // Reopen with a BUMPED semanticVersion → the index's stored keys are stale.
  const db = openFile(path, regWith(geoHash("com.example/geo_hash", 2)));
  // Reads still correct: a plain read (no index) and one that COULD use the index (skipped → heap
  // scan) both return the right rows — never a silent stale-key read.
  assert.deepEqual(idsFile(db, "SELECT id FROM t ORDER BY id"), [1n, 2n]);
  assert.deepEqual(idsFile(db, "SELECT id FROM t WHERE geo_hash(a) = 30"), [1n]);
  // A write that would maintain the stale index is refused (XX002) — the table is read-only.
  assert.equal(
    errCodeOf(() => queryOutcome(db, "INSERT INTO t VALUES (3, 3)")),
    "XX002",
  );
  db.close();
});

test("host-dep index reopen with a different component is unusable", () => {
  const path = tmpFile("hostfunc_index_component.jed");
  createFile(path, regWith(geoHash("com.example/geo_hash", 1)), [
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
    "INSERT INTO t VALUES (1, 3)",
    "CREATE INDEX ix ON t (geo_hash(a))",
  ]);
  // Reopen with a DIFFERENT component id for the same name/signature → a different implementation.
  const db = openFile(path, regWith(geoHash("org.other/geo_hash", 1)));
  assert.deepEqual(idsFile(db, "SELECT id FROM t WHERE geo_hash(a) = 30"), [1n]);
  assert.equal(
    errCodeOf(() => queryOutcome(db, "INSERT INTO t VALUES (2, 3)")),
    "XX002",
  );
  db.close();
});

test("host-dep index reopen with the function missing", () => {
  const path = tmpFile("hostfunc_index_missing.jed");
  createFile(path, regWith(geoHash("com.example/geo_hash", 1)), [
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
    "INSERT INTO t VALUES (1, 3), (2, 7)",
    "CREATE INDEX ix ON t (geo_hash(a))",
  ]);
  // Reopen with NO extensions: the index expression can no longer resolve.
  const db = openFile(path, new Environment());
  // A read that does not reference the missing function still works (the index is simply unused).
  assert.deepEqual(idsFile(db, "SELECT id FROM t ORDER BY id"), [1n, 2n]);
  // A write that would maintain the index needs the missing function → 42883 (resolution fails).
  assert.equal(
    errCodeOf(() => queryOutcome(db, "INSERT INTO t VALUES (3, 3)")),
    "42883",
  );
  db.close();
});

// geo_hash(i64) -> i64 at version with a COARSER kernel (a / 10), so rows that were distinct under
// v1's a * 10 can collide — the UNIQUE re-check REINDEX performs.
function geoHashCoarse(component: string, version: number): HostFunctionSpec {
  return {
    name: "geo_hash",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, args) => intValue(asInt(args[0]!) / 10n),
    volatility: "immutable",
    componentId: component,
    semanticVersion: version,
  };
}

test("host-dep index REINDEX repairs a version bump", () => {
  // REINDEX (spec/design/indexes.md §10) rebuilds a stale host-dependency index against the CURRENT
  // registry and re-records its component/version, so the table is writable again — and stays so
  // across a reopen in the same environment (the new dependency is what was persisted).
  const path = tmpFile("hostfunc_index_reindex.jed");
  createFile(path, regWith(geoHash("com.example/geo_hash", 1)), [
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
    "INSERT INTO t VALUES (1, 3), (2, 7)",
    "CREATE INDEX ix ON t (geo_hash(a))",
  ]);
  {
    const db = openFile(path, regWith(geoHash("com.example/geo_hash", 2)));
    assert.equal(
      errCodeOf(() => queryOutcome(db, "INSERT INTO t VALUES (3, 3)")),
      "XX002",
    );
    // A rolled-back REINDEX leaves the stale pin in place.
    const s = db.session({});
    queryOutcome(s, "BEGIN");
    queryOutcome(s, "REINDEX INDEX ix");
    queryOutcome(s, "ROLLBACK");
    assert.equal(
      errCodeOf(() => queryOutcome(s, "INSERT INTO t VALUES (3, 3)")),
      "XX002",
    );
    s.close();
    // The committed rebuild repairs it, charging the CREATE INDEX build scan.
    const o = queryOutcome(db, "REINDEX TABLE t");
    assert.equal(o.kind, "statement");
    assert.ok(o.kind === "statement" && o.cost > 0n, "REINDEX charges its build scan");
    queryOutcome(db, "INSERT INTO t VALUES (3, 3)");
    assert.deepEqual(idsFile(db, "SELECT id FROM t WHERE geo_hash(a) = 30 ORDER BY id"), [1n, 3n]);
    db.close();
  }
  const db = openFile(path, regWith(geoHash("com.example/geo_hash", 2)));
  // The re-recorded v2 dependency persisted.
  queryOutcome(db, "INSERT INTO t VALUES (4, 7)");
  db.close();
});

test("host-dep index REINDEX refusals", () => {
  const path = tmpFile("hostfunc_index_reindex_refusals.jed");
  createFile(path, regWith(geoHash("com.example/geo_hash", 1)), [
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
    "INSERT INTO t VALUES (1, 3), (2, 7)",
    "CREATE UNIQUE INDEX ix ON t (geo_hash(a))",
  ]);
  // The function is gone: the expression cannot be re-admitted (42883), and nothing changes.
  {
    const db = openFile(path, new Environment());
    assert.equal(
      errCodeOf(() => queryOutcome(db, "REINDEX INDEX ix")),
      "42883",
    );
    assert.equal(
      errCodeOf(() => queryOutcome(db, "REINDEX TABLE t")),
      "42883",
    );
    assert.equal(
      errCodeOf(() => queryOutcome(db, "REINDEX DATABASE")),
      "42883",
    );
    db.close();
  }
  // The new implementation is no longer IMMUTABLE: 42P17, as CREATE INDEX would say.
  {
    const volatileGeo: HostFunctionSpec = {
      name: "geo_hash",
      argTypes: ["i64"],
      result: "i64",
      kernel: (_ctx, args) => intValue(asInt(args[0]!) * 10n),
      componentId: "com.example/geo_hash",
      semanticVersion: 2,
    };
    const db = openFile(path, regWith(volatileGeo));
    assert.equal(
      errCodeOf(() => queryOutcome(db, "REINDEX INDEX ix")),
      "42P17",
    );
    db.close();
  }
  // The new implementation maps both rows to one key: the UNIQUE rebuild re-checks (23505) and the
  // stale index stays in place (writes still refused XX002).
  {
    const db = openFile(path, regWith(geoHashCoarse("com.example/geo_hash", 2)));
    assert.throws(() => queryOutcome(db, "INSERT INTO t VALUES (3, 4)"));
    assert.equal(
      errCodeOf(() => queryOutcome(db, "REINDEX INDEX ix")),
      "23505",
    );
    assert.equal(
      errCodeOf(() => queryOutcome(db, "INSERT INTO t VALUES (3, 30)")),
      "XX002",
    );
    db.close();
  }
});

// ---------------------------------------------------------------------------------------------
// The batched kernel ABI (extensibility.md §4.2.1). Batching is host-observable only (how often, and
// over how many rows, a kernel runs); rows, cost, and errors must be identical to batch-of-one. These
// mirror the Rust/Go batch tests one-for-one.
// ---------------------------------------------------------------------------------------------

// host_twice(i64) -> i64 as a BATCH kernel: doubles each row; throws at the row whose value is
// `failAt` (the prefix rule — the rows before it are pushed first). Records each call's row count.
function twiceBatched(
  calls: number[],
  volatility: "immutable" | "volatile",
  failAt: bigint | null,
): HostFunctionSpec {
  return {
    name: "host_twice",
    argTypes: ["i64"],
    result: "i64",
    batchKernel: (_ctx, args, out) => {
      calls.push(args[0]!.length);
      for (const v of args[0]!) {
        const x = asInt(v);
        if (x === failAt)
          throw new EngineError("invalid_parameter_value", `host_twice refuses ${x}`);
        out.push(intValue(x * 2n));
      }
    },
    volatility,
    cost: 5n,
  };
}

// The same function as a SINGLE-ROW kernel — the batch-of-one reference.
function twiceRow(calls: number[], failAt: bigint | null): HostFunctionSpec {
  return {
    name: "host_twice",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, args) => {
      calls.push(1);
      const x = asInt(args[0]!);
      if (x === failAt) throw new EngineError("invalid_parameter_value", `host_twice refuses ${x}`);
      return intValue(x * 2n);
    },
    volatility: "immutable",
    cost: 5n,
  };
}

// A table t(id i64 PRIMARY KEY, a i64) of `n` rows (g, g), with `a` NULL where g % 10 = 0.
function batchDb(f: HostFunctionSpec, n: number): Session {
  return dbExt(regWith(f), [
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
    `INSERT INTO t SELECT g, CASE WHEN g % 10 = 0 THEN NULL ELSE g END FROM generate_series(1, ${n}) AS g`,
  ]);
}

// { rows, cost } of a query, or its "code message" error.
function runQ(s: Session, sql: string): { rows: Value[][]; cost: bigint } | string {
  try {
    const o = queryOutcome(s, sql);
    if (o.kind !== "query") throw new Error(`expected a query result for ${sql}`);
    return { rows: o.rows, cost: o.cost };
  } catch (e) {
    if (e instanceof EngineError) return `${e.code()} ${e.message}`;
    throw e;
  }
}

test("batch kernel is called once per chunk", () => {
  // 2500 rows (250 of them NULL) through the buffered projection: three chunks of ≤1024 rows, each
  // one kernel call over its non-NULL rows only (strict).
  const calls: number[] = [];
  const s = batchDb(twiceBatched(calls, "immutable", null), 2500);
  const got = runQ(s, "SELECT id, host_twice(a) FROM t");
  assert.ok(typeof got !== "string", String(got));
  assert.equal(got.rows.length, 2500);
  for (const r of got.rows) {
    const id = asInt(r[0]!);
    if (id % 10n === 0n) assert.equal(r[1]!.kind, "null");
    else assert.equal(asInt(r[1]!), id * 2n);
  }
  assert.deepEqual(calls, [922, 922, 406]);
});

test("batch matches the row kernel in rows and cost", () => {
  // The same query against a batch kernel and a single-row kernel: identical rows and cost.
  const sqls = [
    "SELECT id, host_twice(a) FROM t",
    "SELECT id, host_twice(a), host_twice(id) FROM t WHERE id > 100",
    "SELECT a, host_twice(a) FROM t ORDER BY a DESC LIMIT 7 OFFSET 3",
    "SELECT x.id, host_twice(y.a) FROM t AS x JOIN t AS y ON x.id = y.id + 1",
    "SELECT host_twice(count(*)) FROM t",
  ];
  for (const sql of sqls) {
    const batched = batchDb(twiceBatched([], "immutable", null), 1500);
    const single = batchDb(twiceRow([], null), 1500);
    assert.deepEqual(runQ(batched, sql), runQ(single, sql), sql);
  }
});

test("volatile batch kernel is called per row", () => {
  // A volatile function's call set stays exactly the scalar one: one-row batches, one per non-NULL
  // row.
  const calls: number[] = [];
  const s = batchDb(twiceBatched(calls, "volatile", null), 30);
  runQ(s, "SELECT host_twice(a) FROM t");
  assert.deepEqual(calls, new Array(27).fill(1));
});

test("single-row kernel is never prefetched", () => {
  // A single-row kernel gains nothing from a batch (the registry loops it per row), so it is called
  // exactly on the rows replay evaluates — at the buffered projection and at a pulled site alike.
  const calls: number[] = [];
  const s = batchDb(twiceRow(calls, null), 30);
  runQ(s, "SELECT host_twice(a) FROM t");
  runQ(s, "SELECT host_twice(a) FROM t ORDER BY id LIMIT 5 OFFSET 3");
  assert.deepEqual(calls, new Array(27 + 5).fill(1));
});

test("batch error raises at the scalar row", () => {
  // The kernel fails at a = 57. Alone, that is the error; with an earlier per-row error in the same
  // projection (division by zero at id = 40) the earlier row still wins, exactly as the single-row
  // kernel orders them.
  for (const sql of [
    "SELECT host_twice(a) FROM t",
    "SELECT 1 / (id - 40), host_twice(a) FROM t",
    "SELECT host_twice(a), 1 / (id - 40) FROM t",
    "SELECT host_twice(a), 1 / (id - 60) FROM t",
  ]) {
    const batched = batchDb(twiceBatched([], "immutable", 57n), 200);
    const single = batchDb(twiceRow([], 57n), 200);
    const got = runQ(batched, sql);
    assert.equal(typeof got, "string", sql);
    assert.deepEqual(got, runQ(single, sql), sql);
  }
});

test("batch cost abort matches the row kernel and bounds speculation", () => {
  // Under a ceiling the abort is the single-row kernel's (same code, same accrued cost), and the
  // prefetch ran the kernel over no more rows than the budget could pay for (§4.2.1).
  const calls: number[] = [];
  const batched = batchDb(twiceBatched(calls, "immutable", null), 2000);
  const single = batchDb(twiceRow([], null), 2000);
  const budget = 200n;
  batched.setMaxCost(budget);
  single.setMaxCost(budget);
  const sql = "SELECT id, host_twice(a) FROM t";
  const b = runQ(batched, sql);
  const s = runQ(single, sql);
  assert.equal(typeof b, "string");
  assert.ok(String(b).startsWith("54P01 "), String(b));
  assert.equal(b, s);
  const speculated = calls.reduce((a, c) => a + c, 0);
  assert.ok(speculated <= Number(budget / 5n) + 1, `kernel ran over ${speculated} rows`);
});

test("batch through the streaming cursor matches", () => {
  // The lazy query() cursor drives the same buffered projection: same rows, chunked calls.
  const calls: number[] = [];
  const s = batchDb(twiceBatched(calls, "immutable", null), 1100);
  const rows: Value[][] = [];
  const cur = s.query("SELECT host_twice(a) FROM t");
  try {
    for (const r of cur) rows.push(r);
  } finally {
    cur.close();
  }
  assert.equal(rows.length, 1100);
  assert.equal(asInt(rows[0]![0]!), 2n);
  assert.equal(rows[9]![0]!.kind, "null");
  assert.deepEqual(calls, [922, 68]);
});

test("batch through the eager materialized drive matches", () => {
  // TS-only: a top-level SELECT drains through the lazy cursor above, so the eager drive
  // (drainEmitterEager — a WITH body, a set-operation arm, a derived table, INSERT … SELECT) is
  // reached through a WITH wrapper here. Same chunked calls, and the same rows/cost as the row kernel.
  const calls: number[] = [];
  const s = batchDb(twiceBatched(calls, "immutable", null), 2500);
  const sql = "WITH w AS (SELECT 1) SELECT id, host_twice(a) FROM t";
  const got = runQ(s, sql);
  assert.deepEqual(calls, [922, 922, 406]);
  assert.deepEqual(got, runQ(batchDb(twiceRow([], null), 2500), sql));
});

test("batch shape violations are 22000", () => {
  // Too few results on a normal return, and too many, are caught rather than misattributed.
  const shaped = (extra: boolean): HostFunctionSpec => ({
    name: "host_shape",
    argTypes: ["i64"],
    result: "i64",
    batchKernel: (_ctx, args, out) => {
      const n = args[0]!.length;
      const want = extra ? n + 1 : n - 1;
      for (let i = 0; i < want; i++) out.push(intValue(0n));
    },
    volatility: "immutable",
  });
  for (const extra of [false, true]) {
    const s = batchDb(shaped(extra), 20);
    assert.equal(
      errCodeOf(() => queryOutcome(s, "SELECT host_shape(a) FROM t")),
      "22000",
      `extra=${extra}`,
    );
  }
  // A wrong-typed result in a batch is caught at its own row too.
  const s = batchDb(
    {
      name: "host_liar",
      argTypes: ["i64"],
      result: "i64",
      batchKernel: (_ctx, args, out) => {
        for (const _ of args[0]!) out.push(textValue("oops"));
      },
      volatility: "immutable",
    },
    20,
  );
  assert.equal(
    errCodeOf(() => queryOutcome(s, "SELECT host_liar(a) FROM t")),
    "22000",
  );
});

test("batch kernel serves a lone call", () => {
  // Outside a prefetching site (a FROM-less SELECT, a WHERE filter) a batch kernel is handed a
  // one-row batch.
  const calls: number[] = [];
  const s = batchDb(twiceBatched(calls, "immutable", null), 5);
  assert.equal(asInt(oneVal(s, "SELECT host_twice(21)")), 42n);
  const rows = rowsOf(s, "SELECT id FROM t WHERE host_twice(a) = 6");
  assert.deepEqual(
    rows.map((r) => asInt(r[0]!)),
    [3n],
  );
  assert.deepEqual(calls, new Array(6).fill(1));
});

test("zero-argument batch kernel is never prefetched", () => {
  // A zero-argument batch kernel receives no columns, so it cannot learn a batch's row count; the
  // engine therefore never prefetches a zero-argument call and always hands it a one-row batch
  // (§4.2.1). A kernel that appends one result per call is correct. STABLE, not IMMUTABLE: an
  // immutable call of no arguments is a constant folded once at plan time (planner.md §3.7), while a
  // stable one is evaluated per row and still eligible for prefetch.
  let calls = 0;
  const seven: HostFunctionSpec = {
    name: "host_seven",
    argTypes: [],
    result: "i64",
    batchKernel: (_ctx, args, out) => {
      assert.equal(args.length, 0);
      calls++;
      out.push(intValue(7n));
    },
    volatility: "stable",
  };
  const s = batchDb(seven, 30);
  const rows = rowsOf(s, "SELECT id, host_seven() FROM t");
  assert.equal(rows.length, 30);
  for (const r of rows) assert.equal(asInt(r[1]!), 7n);
  assert.equal(calls, 30);
});

test("exactly one of kernel and batchKernel is required", () => {
  // Both, or neither, is rejected 22023 at registration (the code a negative cost uses).
  const r = new EnvironmentBuilder();
  const base = { name: "host_k", argTypes: [] as [], result: "i64" as const };
  assert.equal(
    errCodeOf(() => r.registerFunction(base)),
    "22023",
  );
  assert.equal(
    errCodeOf(() =>
      r.registerFunction({
        ...base,
        kernel: () => intValue(0n),
        batchKernel: (_ctx, _args, out) => {
          out.push(intValue(0n));
        },
      }),
    ),
    "22023",
  );
});

// name(i64) -> result: f of its argument, unchecked — so the SQL picks the returned integer.
function hostNarrow(
  name: string,
  result: HostFunctionSpec["result"],
  f: (x: bigint) => bigint,
): HostFunctionSpec {
  return {
    name,
    argTypes: ["i64"],
    result,
    kernel: (_ctx, args) => intValue(f(asInt(args[0]!))),
    volatility: "immutable",
  };
}

test("out-of-range integer result is 22003", () => {
  // The "int" value carries every integer width, so a kernel declared `-> i32` can hand back 2^40:
  // the kind matches, but the value does not fit. It is trapped 22003 at the call (spec/design/
  // extensibility.md §4.2) — before the fix it surfaced as an "i32" 1099511627776, compared as one,
  // and CAST to i64 silently kept it; only a column write's own range check caught it.
  const id = (x: bigint) => x;
  const s = dbExt(
    regWith(
      hostNarrow("host_i16", "i16", id),
      hostNarrow("host_i32", "i32", id),
      hostNarrow("host_i64", "i64", id),
      // TS-only: the bigint carrier is unbounded, so even a declared i64 can be exceeded.
      hostNarrow("host_i64_wide", "i64", (x) => x * 2n ** 32n),
    ),
    ["CREATE TABLE c (id i32 PRIMARY KEY, v i32)"],
  );
  // The declared width's boundaries are accepted; one past either end is 22003.
  for (const [sql, want] of [
    ["SELECT host_i16(32767)", 32767n],
    ["SELECT host_i16(-32768)", -32768n],
    ["SELECT host_i32(2147483647)", 2147483647n],
    ["SELECT host_i32(-2147483648)", -2147483648n],
    ["SELECT host_i64(9223372036854775807)", 9223372036854775807n],
  ] as const) {
    assert.equal(asInt(oneVal(s, sql)), want, sql);
  }
  for (const sql of [
    "SELECT host_i16(32768)",
    "SELECT host_i16(-32769)",
    "SELECT host_i32(2147483648)",
    "SELECT host_i32(-2147483649)",
    "SELECT host_i64_wide(2147483648)",
    // Formerly leaked: a comparison and a widening cast observed the out-of-range value.
    "SELECT host_i32(1099511627776) > 5",
    "SELECT CAST(host_i32(1099511627776) AS i64)",
    // A write of it is the same 22003, and nothing is stored.
    "INSERT INTO c SELECT 1, host_i32(1099511627776)",
  ]) {
    assert.equal(
      errCodeOf(() => queryOutcome(s, sql)),
      "22003",
      sql,
    );
  }
  // The error names the declared type (the built-in overflow shape).
  const msg = runQ(s, "SELECT host_i32(1099511627776)");
  assert.ok(
    typeof msg === "string" && msg.endsWith("value out of range for type i32"),
    String(msg),
  );
  assert.equal(rowsOf(s, "SELECT id FROM c").length, 0);
});

// host_scale(i64) -> i32 as a BATCH kernel returning x * 100_000_000 — in range for x <= 21, out of
// range from x = 22. The kernel itself never fails; the engine's range check does. Its batch-of-one
// reference is hostNarrow("host_scale", "i32", x * 100_000_000).
const scaleBatched: HostFunctionSpec = {
  name: "host_scale",
  argTypes: ["i64"],
  result: "i32",
  batchKernel: (_ctx, args, out) => {
    for (const v of args[0]!) out.push(intValue(asInt(v) * 100_000_000n));
  },
  volatility: "immutable",
};

test("batch out-of-range raises at the scalar row", () => {
  // A prefetched batch result is range-checked at replay, row by row, so the 22003 at a = 22 orders
  // against other per-row errors exactly as the single-row kernel's does (§4.2.1): an earlier
  // division by zero (id = 10) wins, a later one (id = 40) does not.
  for (const [sql, want] of [
    ["SELECT host_scale(a) FROM t", "22003"],
    ["SELECT 1 / (id - 10), host_scale(a) FROM t", "22012"],
    ["SELECT host_scale(a), 1 / (id - 10) FROM t", "22012"],
    ["SELECT host_scale(a), 1 / (id - 40) FROM t", "22003"],
    ["SELECT 1 / (id - 40), host_scale(a) FROM t", "22003"],
  ] as const) {
    const batched = batchDb(scaleBatched, 200);
    const single = batchDb(
      hostNarrow("host_scale", "i32", (x) => x * 100_000_000n),
      200,
    );
    const got = runQ(batched, sql);
    assert.ok(typeof got === "string" && got.startsWith(want), `${sql}: ${String(got)}`);
    assert.deepEqual(got, runQ(single, sql), sql);
  }
});

// Pulled sites: the read-ahead window (extensibility.md §4.2.1 "In-hand and pulled sites").
// ---------------------------------------------------------------------------------------------

// runQ either streamed at top level through the lazy cursor, or materialized as a CTE body
// (WITH c AS (…) SELECT * FROM c), which runs it through the eager drive.
function runVia(
  s: { query(sql: string, params: Value[]): ReturnType<Session["query"]> },
  sql: string,
  materialized: boolean,
): { rows: Value[][]; cost: bigint } | string {
  const q = materialized ? `WITH c AS (${sql}) SELECT * FROM c` : sql;
  try {
    const o = queryOutcome(s, q);
    if (o.kind !== "query") throw new Error(`expected a query result for ${q}`);
    return { rows: o.rows, cost: o.cost };
  } catch (e) {
    if (e instanceof EngineError) return `${e.code()} ${e.message}`;
    throw e;
  }
}

// The rows of a query run as runVia does (which must succeed).
function rowsVia(s: Session, sql: string, materialized: boolean): Value[][] {
  const got = runVia(s, sql, materialized);
  if (typeof got === "string") throw new Error(`${sql}: ${got}`);
  return got.rows;
}

// The kernel call sizes a full streaming scan of batchDb(_, n) makes: one call per 64-row read-ahead
// window, over that window's non-NULL rows (every 10th `a` is NULL).
function windowCalls(n: number): number[] {
  const calls: number[] = [];
  for (let lo = 1; lo <= n; lo += 64) {
    let c = 0;
    for (let id = lo; id < lo + 64 && id <= n; id++) if (id % 10 !== 0) c++;
    calls.push(c);
  }
  return calls;
}

test("batch streaming scan reads ahead one window per chunk", () => {
  // A full scan in primary-key order streams; with a host call in the projection it reads 64 rows
  // ahead and the kernel runs once per window over its non-NULL rows — through both drives.
  for (const materialized of [false, true]) {
    const calls: number[] = [];
    const s = batchDb(twiceBatched(calls, "immutable", null), 2500);
    const rows = rowsVia(s, "SELECT id, host_twice(a) FROM t ORDER BY id", materialized);
    assert.equal(rows.length, 2500);
    assert.deepEqual(rows[6], [intValue(7n), intValue(14n)]);
    assert.equal(rows[9]![1]!.kind, "null");
    assert.deepEqual(calls, windowCalls(2500), `materialized=${materialized}`);
  }
});

test("batch streaming scan batches the WHERE filter", () => {
  // The WHERE predicate's call (beneath a comparison) prefetches over every pulled row of the window;
  // the projection's call prefetches from the first row that reaches it.
  for (const materialized of [false, true]) {
    const calls: number[] = [];
    const s = batchDb(twiceBatched(calls, "immutable", null), 2500);
    const rows = rowsVia(
      s,
      "SELECT id FROM t WHERE host_twice(a) > 4990 ORDER BY id",
      materialized,
    );
    assert.equal(rows.length, 4); // a = 2496..2499 (2500 is NULL)
    assert.deepEqual(calls, windowCalls(2500), `materialized=${materialized}`);
  }
});

test("batch streaming window is bounded by LIMIT", () => {
  // LIMIT 5 OFFSET 3 can emit at most 8 rows, so the window is 8 rows and the projection's chunk
  // starts at the first emitted row; LIMIT 1 degenerates to batch-of-one.
  for (const materialized of [false, true]) {
    const calls: number[] = [];
    const s = batchDb(twiceBatched(calls, "immutable", null), 2500);
    rowsVia(s, "SELECT host_twice(a) FROM t ORDER BY id LIMIT 5 OFFSET 3", materialized);
    rowsVia(s, "SELECT host_twice(a) FROM t ORDER BY id LIMIT 1", materialized);
    assert.deepEqual(calls, [5, 1], `materialized=${materialized}`);
  }
});

test("batch streaming sort reads ahead", () => {
  // A single-table ORDER BY a non-key column streams out of the sorter; its projection reads the
  // sorted rows ahead one 64-row window at a time (250 NULLs sort first under DESC, so the fourth
  // window holds the first 6 values; then 35 full windows and a 4-row tail).
  for (const materialized of [false, true]) {
    const calls: number[] = [];
    const s = batchDb(twiceBatched(calls, "immutable", null), 2500);
    const rows = rowsVia(s, "SELECT a, host_twice(a) FROM t ORDER BY a DESC", materialized);
    assert.deepEqual(rows[250], [intValue(2499n), intValue(4998n)]);
    assert.deepEqual(calls, [6, ...new Array(35).fill(64), 4], `materialized=${materialized}`);
  }
});

test("batch pulled sites match the row kernel in rows and cost", () => {
  // Rows and cost are identical to the single-row kernel at every pulled site and shape, through both
  // the lazy and the materialized drive.
  const sqls = [
    "SELECT id, host_twice(a) FROM t ORDER BY id",
    "SELECT id, host_twice(a) + 1, -host_twice(id) FROM t WHERE host_twice(a) > 100 ORDER BY id DESC",
    "SELECT id, host_twice(a) FROM t WHERE id BETWEEN 100 AND 1300 ORDER BY id",
    "SELECT id, host_twice(a) FROM t WHERE id IN (5, 50, 500, 1400) ORDER BY id",
    "SELECT DISTINCT id, host_twice(a) FROM t ORDER BY id",
    "SELECT host_twice(a) FROM t ORDER BY id LIMIT 7 OFFSET 1000",
    "SELECT id FROM t WHERE host_twice(a) IS NULL ORDER BY id",
    "SELECT a, host_twice(a), host_twice(id) > 50 FROM t ORDER BY a DESC",
    "SELECT a, host_twice(a) FROM t ORDER BY a LIMIT 9 OFFSET 1100",
  ];
  for (const sql of sqls) {
    for (const materialized of [false, true]) {
      const batched = batchDb(twiceBatched([], "immutable", null), 1500);
      const single = batchDb(twiceRow([], null), 1500);
      const b = runVia(batched, sql, materialized);
      assert.ok(typeof b !== "string", `${sql}: ${String(b)}`);
      assert.deepEqual(b, runVia(single, sql, materialized), `${sql} materialized=${materialized}`);
    }
  }
});

test("batch pulled sites raise at the scalar row", () => {
  // The kernel fails at a = 57; an earlier per-row error (division by zero at id = 40, in the
  // projection or the filter) still wins, exactly as the single-row kernel orders them.
  for (const sql of [
    "SELECT host_twice(a) FROM t ORDER BY id",
    "SELECT id FROM t WHERE host_twice(a) > 0 ORDER BY id",
    "SELECT 1 / (id - 40), host_twice(a) FROM t ORDER BY id",
    "SELECT host_twice(a) FROM t WHERE 1 / (id - 40) > 0 ORDER BY id",
    "SELECT host_twice(a) FROM t WHERE host_twice(id) / (id - 60) > -10 ORDER BY id",
    "SELECT a, host_twice(a) FROM t ORDER BY a",
  ]) {
    for (const materialized of [false, true]) {
      const batched = batchDb(twiceBatched([], "immutable", 57n), 200);
      const single = batchDb(twiceRow([], 57n), 200);
      const b = runVia(batched, sql, materialized);
      assert.equal(typeof b, "string", sql);
      assert.deepEqual(b, runVia(single, sql, materialized), `${sql} materialized=${materialized}`);
    }
  }
});

test("batch error on an unreached row starts a new chunk", () => {
  // The kernel fails at a = 57, but the WHERE rejects that row, so replay never evaluates the call
  // there: the speculative error is dropped and the next row starts a new chunk.
  for (const materialized of [false, true]) {
    const calls: number[] = [];
    const batched = batchDb(twiceBatched(calls, "immutable", 57n), 2500);
    const single = batchDb(twiceRow([], 57n), 2500);
    const sql = "SELECT id, host_twice(a) FROM t WHERE id % 1000 <> 57 ORDER BY id";
    const b = runVia(batched, sql, materialized);
    assert.ok(typeof b !== "string", String(b));
    assert.deepEqual(b, runVia(single, sql, materialized));
    // Window 1 (rows 1-64): the chunk from row 1 fails at 57; the chunk from row 58 covers the rest of
    // the window (58, 59, 61..64). Every later window is one call.
    const w = windowCalls(2500);
    assert.deepEqual(calls, [w[0], 6, ...w.slice(1)], `materialized=${materialized}`);
  }
});

test("batch pulled cost abort matches the row kernel", () => {
  // Under a ceiling the abort row is the single-row kernel's — in the projection and in the filter,
  // through both drives — and the kernel ran over no more rows than the budget could pay.
  for (const sql of [
    "SELECT id, host_twice(a) FROM t ORDER BY id",
    "SELECT id FROM t WHERE host_twice(a) > 0 ORDER BY id",
    "SELECT a, host_twice(a) FROM t ORDER BY a",
  ]) {
    for (const materialized of [false, true]) {
      const calls: number[] = [];
      const batched = batchDb(twiceBatched(calls, "immutable", null), 2000);
      const single = batchDb(twiceRow([], null), 2000);
      const budget = 300n;
      batched.setMaxCost(budget);
      single.setMaxCost(budget);
      const b = runVia(batched, sql, materialized);
      assert.ok(String(b).startsWith("54P01 "), `${sql}: ${String(b)}`);
      assert.equal(b, runVia(single, sql, materialized), `${sql} materialized=${materialized}`);
      const speculated = calls.reduce((a, c) => a + c, 0);
      assert.ok(
        speculated <= Number(budget / 5n) + 1,
        `${sql}: kernel ran over ${speculated} rows`,
      );
    }
  }
});

test("batch streaming scan storage errors match the row kernel", () => {
  // A corrupted page must surface exactly as under the single-row kernel — a read-ahead that meets it
  // defers the error to the row the per-row pull would have met it at, so the kernel's own error at
  // a = 57 still wins when it comes first, and a LIMIT that stops first never sees it. Corrupt each
  // body page of a multi-leaf file in turn. The kernel's error value (a = 57) is at id 207, in the
  // third leaf, so a corrupted second leaf is met first.
  const PAGE = 256;
  const dir = mkdtempSync(join(tmpdir(), "jed-host-batch-"));
  try {
    const path = join(dir, "seed.jed");
    const seed = create(path, { pageSize: PAGE });
    execute(seed, "CREATE TABLE t (id i64 PRIMARY KEY, a i64)");
    execute(
      seed,
      "INSERT INTO t SELECT g, CASE WHEN g % 10 = 0 THEN NULL ELSE g - 150 END FROM generate_series(1, 300) AS g",
    );
    // Publish the same rows once more, so a damaged newest generation cannot recover to an older,
    // different root (the checksum.test.ts seed). A metadata mutation is required: an empty writable
    // transaction no longer publishes (transactions.md §2.1).
    execute(seed, "ANALYZE t");
    close(seed);
    const clean = readFileSync(path);
    // Separate copies: each handle locks its own file.
    const openCopy = (name: string, bytes: Uint8Array, f: HostFunctionSpec): Database | null => {
      const p = join(dir, name);
      writeFileSync(p, bytes);
      try {
        return openDatabase(p, { skipFsync: true, environment: regWith(f) });
      } catch {
        return null; // a corrupted routing/catalog page fails at open, before any scan
      }
    };
    let detected = 0;
    for (let i = 2; i < Math.floor(clean.length / PAGE); i++) {
      const bytes = Uint8Array.from(clean);
      bytes[i * PAGE + 16]! ^= 0xff;
      const batched = openCopy("batched.jed", bytes, twiceBatched([], "immutable", 57n));
      const single = openCopy("single.jed", bytes, twiceRow([], 57n));
      try {
        if (batched === null || single === null) continue;
        for (const sql of [
          "SELECT id, host_twice(a) FROM t ORDER BY id",
          "SELECT id, host_twice(a) FROM t ORDER BY id LIMIT 40",
          "SELECT id, host_twice(a) FROM t ORDER BY id LIMIT 200",
          "SELECT id, host_twice(id) FROM t ORDER BY id",
        ]) {
          for (const materialized of [false, true]) {
            const s = runVia(single, sql, materialized);
            if (typeof s === "string" && s.startsWith("XX001")) detected++;
            assert.deepEqual(
              runVia(batched, sql, materialized),
              s,
              `page ${i}: ${sql} materialized=${materialized}`,
            );
          }
        }
      } finally {
        batched?.close();
        single?.close();
      }
    }
    assert.ok(detected > 0, "a corrupted leaf should fail a scan");
  } finally {
    rmSync(dir, { recursive: true, force: true });
  }
});

// ---- Host functions in DEFAULT / CHECK (spec/design/extensibility.md §7.1, step 4b). ----

// scaledGeo is geo_hash(i64) -> i64 = a * factor under the given component/version, left VOLATILE
// (the default): a CHECK has no volatility gate (§7.1.2), only a component-identity requirement.
function scaledGeo(component: string, version: number, factor: bigint): HostFunctionSpec {
  return {
    name: "geo_hash",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, args) => intValue(asInt(args[0]!) * factor),
    componentId: component,
    semanticVersion: version,
  };
}

// unversionedGeo is geo_hash(i64) -> i64 = a * 10 with NO component identity.
function unversionedGeo(): HostFunctionSpec {
  return {
    name: "geo_hash",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, args) => intValue(asInt(args[0]!) * 10n),
  };
}

function wantHostCode(q: Session | Database, sql: string, code: string): void {
  assert.equal(
    errCodeOf(() => queryOutcome(q, sql)),
    code,
    sql,
  );
}

function wantHostOK(q: Session | Database, sql: string): void {
  queryOutcome(q, sql);
}

test("host function check admission", () => {
  // An unversioned host function cannot back a CHECK in any position (42P17)...
  const s = dbExt(regWith(unversionedGeo()), ["CREATE TABLE u (a i64)"]);
  wantHostCode(s, "CREATE TABLE t (a i64 CHECK (geo_hash(a) < 100))", "42P17");
  wantHostCode(s, "CREATE TABLE t (a i64, CHECK (geo_hash(a) < 100))", "42P17");
  wantHostCode(s, "ALTER TABLE u ADD CONSTRAINT c CHECK (geo_hash(a) < 100)", "42P17");
  // ...but a DEFAULT has no admission rule: any host function, any volatility, no identity.
  s.execute("CREATE TABLE d (id i64 PRIMARY KEY, b i64 DEFAULT geo_hash(5))");
  s.execute("INSERT INTO d (id) VALUES (1)");
  assert.equal(asInt(oneVal(s, "SELECT b FROM d")), 50n);
  // A VOLATILE but versioned host function is admitted into a CHECK and enforced.
  const s2 = dbExt(regWith(scaledGeo("com.example/geo_hash", 1, 10n)), [
    "CREATE TABLE t (a i64 CHECK (geo_hash(a) < 100))",
  ]);
  s2.execute("INSERT INTO t VALUES (9)");
  wantHostCode(s2, "INSERT INTO t VALUES (10)", "23514");
});

// createCheckFile writes a file whose CHECK `small` calls geo_hash v1 (a * 10 < 100, i.e. a < 10),
// holding the row (1, 9).
function createCheckFile(path: string): void {
  createFile(path, regWith(scaledGeo("com.example/geo_hash", 1, 10n)), [
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64, CONSTRAINT small CHECK (geo_hash(a) < 100))",
    "INSERT INTO t VALUES (1, 9)",
  ]);
}

test("host function check reopen matching", () => {
  const path = tmpFile("hostfunc_check_match.jed");
  createCheckFile(path);
  const db = openFile(path, regWith(scaledGeo("com.example/geo_hash", 1, 10n)));
  try {
    wantHostOK(db, "INSERT INTO t VALUES (2, 5)");
    wantHostCode(db, "INSERT INTO t VALUES (3, 10)", "23514");
    wantHostOK(db, "UPDATE t SET a = 1 WHERE id = 2");
  } finally {
    db.close();
  }
});

test("host function check reopen missing", () => {
  const path = tmpFile("hostfunc_check_missing.jed");
  createCheckFile(path);
  const db = openFile(path, new Environment());
  try {
    // Writes that evaluate the check cannot resolve it (42883); reads and DELETE never evaluate it.
    assert.deepEqual(idsFile(db, "SELECT id FROM t"), [1n]);
    wantHostCode(db, "INSERT INTO t VALUES (2, 1)", "42883");
    wantHostCode(db, "UPDATE t SET a = 1", "42883");
    wantHostOK(db, "DELETE FROM t WHERE id = 1");
    assert.deepEqual(idsFile(db, "SELECT id FROM t"), []);
  } finally {
    db.close();
  }
});

for (const [name, fn] of [
  ["version", scaledGeo("com.example/geo_hash", 2, 10n)],
  ["component", scaledGeo("org.other/geo_hash", 1, 10n)],
] as const) {
  test(`host function check reopen mismatch (${name})`, () => {
    const path = tmpFile(`hostfunc_check_mismatch_${name}.jed`);
    createCheckFile(path);
    const db = openFile(path, regWith(fn));
    try {
      // Every write that evaluates the stale check is refused before mutating anything.
      wantHostCode(db, "INSERT INTO t VALUES (2, 1)", "XX002");
      wantHostCode(db, "UPDATE t SET a = 1", "XX002");
      assert.deepEqual(idsFile(db, "SELECT a FROM t WHERE id = 1"), [9n]);
      // Reads and DELETE never evaluate a check, so a stale one costs them nothing.
      wantHostOK(db, "DELETE FROM t WHERE id = 1");
    } finally {
      db.close();
    }
  });
}

test("host function check rebuild", () => {
  const path = tmpFile("hostfunc_check_rebuild.jed");
  createCheckFile(path);
  // v2 doubles the factor: the rule becomes a < 5, which the stored row (1, 9) violates.
  const v2 = () => regWith(scaledGeo("com.example/geo_hash", 2, 20n));
  const rebuild =
    "ALTER TABLE t DROP CONSTRAINT small, ADD CONSTRAINT small CHECK (geo_hash(a) < 100)";
  let db = openFile(path, v2());
  // The one-statement rebuild re-validates every row with the current implementation: 23514, and the
  // statement rolls back whole, so the stale check is still in place.
  wantHostCode(db, rebuild, "23514");
  wantHostCode(db, "INSERT INTO t VALUES (2, 1)", "XX002");
  wantHostOK(db, "DELETE FROM t WHERE id = 1");
  wantHostOK(db, rebuild);
  wantHostOK(db, "INSERT INTO t VALUES (2, 1)");
  wantHostCode(db, "INSERT INTO t VALUES (3, 9)", "23514");
  db.close();
  // The rebuild persisted the v2 dependency: v2 writes, v1 is now the stale one.
  db = openFile(path, v2());
  wantHostOK(db, "INSERT INTO t VALUES (4, 2)");
  db.close();
  db = openFile(path, regWith(scaledGeo("com.example/geo_hash", 1, 10n)));
  try {
    wantHostCode(db, "INSERT INTO t VALUES (5, 2)", "XX002");
  } finally {
    db.close();
  }
});

test("host function check unrelated statements", () => {
  const path = tmpFile("hostfunc_check_unrelated.jed");
  createFile(path, regWith(scaledGeo("com.example/geo_hash", 1, 10n)), [
    "CREATE TABLE p1 (id i64 PRIMARY KEY)",
    "CREATE TABLE p2 (id i64 PRIMARY KEY)",
    "CREATE TABLE c (id i64 PRIMARY KEY, pid i64 REFERENCES p1 ON DELETE SET NULL, a i64, CHECK (geo_hash(a) < 100))",
    "CREATE TABLE k (id i64 PRIMARY KEY, pid i64 REFERENCES p2 ON DELETE CASCADE, a i64, CHECK (geo_hash(a) < 100))",
    "INSERT INTO p1 VALUES (1)",
    "INSERT INTO p2 VALUES (1)",
    "INSERT INTO c VALUES (1, 1, 1)",
    "INSERT INTO k VALUES (1, 1, 1)",
  ]);
  const db = openFile(path, regWith(scaledGeo("com.example/geo_hash", 2, 10n)));
  try {
    // Adding an unrelated constraint validates only the new one, so the stale check does not block it.
    wantHostOK(db, "ALTER TABLE c ADD CONSTRAINT pos CHECK (a > -100)");
    // An ON DELETE SET NULL action UPDATEs the child, evaluating its stale check: refused, nothing changes.
    wantHostCode(db, "DELETE FROM p1", "XX002");
    assert.deepEqual(idsFile(db, "SELECT id FROM p1"), [1n]);
    // An ON DELETE CASCADE action only deletes child rows, so it never evaluates the check.
    wantHostOK(db, "DELETE FROM p2");
    assert.deepEqual(idsFile(db, "SELECT id FROM k"), []);
  } finally {
    db.close();
  }
});

test("host function check alter type recollects", () => {
  const lim32: HostFunctionSpec = {
    name: "lim",
    argTypes: ["i32"],
    result: "i32",
    kernel: (_ctx, args) => intValue(asInt(args[0]!)),
    componentId: "a/lim",
  };
  const lim64 = (): HostFunctionSpec => ({
    name: "lim",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, args) => intValue(asInt(args[0]!)),
    componentId: "b/lim",
  });
  const path = tmpFile("hostfunc_check_retype.jed");
  createFile(path, regWith(lim32, lim64()), [
    "CREATE TABLE t (id i64 PRIMARY KEY, a i32, CHECK (lim(a) < 100))",
    "INSERT INTO t VALUES (1, 5)",
  ]);
  // The check depends on lim(i32), so a registry without it cannot write.
  let db = openFile(path, regWith(lim64()));
  assert.throws(
    () => queryOutcome(db, "INSERT INTO t VALUES (2, 6)"),
    EngineError,
    "a write without the lim(i32) dependency should be refused",
  );
  db.close();
  // ALTER COLUMN TYPE re-validates every row and re-collects the dependency from the new resolution.
  db = openFile(path, regWith(lim32, lim64()));
  wantHostOK(db, "ALTER TABLE t ALTER COLUMN a TYPE i64");
  db.close();
  db = openFile(path, regWith(lim64()));
  try {
    wantHostOK(db, "INSERT INTO t VALUES (2, 6)");
    wantHostCode(db, "INSERT INTO t VALUES (3, 100)", "23514");
  } finally {
    db.close();
  }
});

test("host function default resolved only when applied", () => {
  const path = tmpFile("hostfunc_default_lazy.jed");
  createFile(path, regWith(unversionedGeo()), [
    "CREATE TABLE t (id i64 PRIMARY KEY, b i64 DEFAULT geo_hash(5), c i64)",
    "INSERT INTO t (id) VALUES (1)",
    "CREATE TABLE p (id i64 PRIMARY KEY)",
    "INSERT INTO p VALUES (0), (1)",
    "CREATE TABLE ch (id i64 PRIMARY KEY, pid i64 DEFAULT geo_hash(0) REFERENCES p ON DELETE SET DEFAULT)",
    "INSERT INTO ch VALUES (1, 1)",
  ]);
  const db = openFile(path, new Environment());
  try {
    // Statements that never apply the default do not need its host function.
    wantHostOK(db, "INSERT INTO t VALUES (2, 7, 7)");
    wantHostOK(db, "INSERT INTO t (id, b) VALUES (3, 1)");
    wantHostOK(db, "INSERT INTO t (id, b) VALUES (3, 1) ON CONFLICT DO NOTHING");
    wantHostOK(db, "INSERT INTO t (id, b) SELECT 4, 4");
    wantHostOK(db, "UPDATE t SET c = 1");
    wantHostOK(db, "DELETE FROM p WHERE id = 99"); // deletes no parent row, so SET DEFAULT never fires
    // Statements that would apply it cannot resolve it.
    wantHostCode(db, "INSERT INTO t (id) VALUES (5)", "42883");
    wantHostCode(db, "INSERT INTO t VALUES (5, DEFAULT, 1)", "42883");
    wantHostCode(db, "INSERT INTO t (id) SELECT 5", "42883");
    wantHostCode(db, "INSERT INTO t DEFAULT VALUES", "42883");
    wantHostCode(db, "UPDATE t SET b = DEFAULT", "42883");
    // Deleting a parent row fires its SET DEFAULT action, whose child UPDATE resolves the default per
    // statement — whether or not a child row matches (here one does).
    wantHostCode(db, "DELETE FROM p WHERE id = 1", "42883");
  } finally {
    db.close();
  }
});

test("host function check error precedes default", () => {
  const path = tmpFile("hostfunc_check_default_order.jed");
  const lim: HostFunctionSpec = {
    name: "lim",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, args) => intValue(asInt(args[0]!)),
  };
  createFile(path, regWith(scaledGeo("com.example/geo_hash", 1, 10n), lim), [
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64, b i64 DEFAULT lim(1), CHECK (geo_hash(a) < 100))",
  ]);
  // A stale check (XX002) and a missing default function (42883): the check resolves first.
  const db = openFile(path, regWith(scaledGeo("com.example/geo_hash", 2, 10n)));
  try {
    wantHostCode(db, "INSERT INTO t (id, a) VALUES (1, 1)", "XX002");
  } finally {
    db.close();
  }
});

// ---- Implicit argument coercion (spec/design/arg-coercion.md §4.2) ----------------------------

// The value kind a kernel received.
function kindOf(v: Value): string {
  switch (v.kind) {
    case "int":
      return "int";
    case "decimal":
      return "decimal";
    case "f64":
      return "f64";
    case "f32":
      return "f32";
    default:
      return "other";
  }
}

// name(argTypes) -> text, returning `tag:` and the kinds of the values it received, so a test sees
// both which overload was selected and what it was handed.
function probe(name: string, argTypes: ScalarType[], tag: string): HostFunctionSpec {
  return {
    name,
    argTypes,
    result: "text",
    kernel: (_ctx, args) => textValue(`${tag}:${args.map(kindOf).join(",")}`),
  };
}

// The batch-kernel form of probe for a one-argument function.
function probeBatched(name: string, arg: ScalarType, tag: string): HostFunctionSpec {
  return {
    name,
    argTypes: [arg],
    result: "text",
    batchKernel: (_ctx, args, out) => {
      for (const v of args[0]!) out.push(textValue(`${tag}:${kindOf(v)}`));
    },
    volatility: "immutable",
  };
}

function coercionDb(...specs: HostFunctionSpec[]): Session {
  return dbExt(regWith(...specs), [
    "CREATE TABLE c (id i32 PRIMARY KEY, s i16, i i32, b i64, r f32)",
    "INSERT INTO c VALUES (1, 2, 3, 4, 0.5), (2, 5, 6, 7, 1.5)",
  ]);
}

function textOf(s: Session, sql: string): string {
  return asText(oneVal(s, sql));
}

test("coercion widens an integer to a host signature", () => {
  const s = coercionDb(probe("f", ["i64"], "i64"));
  assert.equal(textOf(s, "SELECT f(i) FROM c WHERE id = 1"), "i64:int");
  assert.equal(textOf(s, "SELECT f(s) FROM c WHERE id = 1"), "i64:int");
});

test("coercion prefers the nearer integer width", () => {
  const s = coercionDb(probe("f", ["i32"], "i32"), probe("f", ["i64"], "i64"));
  assert.equal(textOf(s, "SELECT f(s) FROM c WHERE id = 1"), "i32:int");
});

test("coercion narrows an integer constant only when it fits", () => {
  const s = coercionDb(probe("f", ["i16"], "i16"), probe("f", ["i32"], "i32"));
  assert.equal(textOf(s, "SELECT f(5)"), "i32:int");
  assert.equal(textOf(s, "SELECT f(-40000)"), "i32:int");
  assert.equal(
    errCodeOf(() => queryOutcome(s, "SELECT f(3000000000)")),
    "42883",
  );
});

test("coercion keeps an integer in its family before decimal", () => {
  const s = coercionDb(probe("f", ["i64"], "i64"), probe("f", ["decimal"], "decimal"));
  assert.equal(textOf(s, "SELECT f(s) FROM c WHERE id = 1"), "i64:int");
});

test("coercion converts an integer for a decimal parameter", () => {
  const s = coercionDb(probe("f", ["decimal"], "decimal"));
  assert.equal(textOf(s, "SELECT f(i) FROM c WHERE id = 1"), "decimal:decimal");
  assert.equal(textOf(s, "SELECT f(7)"), "decimal:decimal");
});

test("coercion converts in a batch kernel", () => {
  // The batched path (§4.2.1) converts each column the same way as the row path.
  const s = coercionDb(probeBatched("f", "decimal", "decimal"), probeBatched("g", "f64", "f64"));
  const rows = rowsOf(s, "SELECT f(i), g(r) FROM c ORDER BY id");
  assert.equal(rows.length, 2);
  for (const r of rows)
    assert.deepEqual(
      r.map((v) => asText(v)),
      ["decimal:decimal", "f64:f64"],
    );
});

test("coercion widens f32 to a host f64 parameter", () => {
  const s = coercionDb(probe("g", ["f64"], "f64"));
  assert.equal(textOf(s, "SELECT g(r) FROM c WHERE id = 1"), "f64:f64");
});

test("coercion admits an integer value into a host float", () => {
  // A constant adapts; an integer value takes its implicit cast to f64 (float.md §6).
  const s = coercionDb(probe("g", ["f64"], "f64"));
  assert.equal(textOf(s, "SELECT g(2)"), "f64:f64");
  assert.equal(textOf(s, "SELECT g(2.5)"), "f64:f64");
  assert.equal(textOf(s, "SELECT g(i) FROM c WHERE id = 1"), "f64:f64");
});

test("coercion: a host beats a costlier built-in", () => {
  // A host sqrt(i32) for an i16 argument scores 1; the built-in sqrt(decimal) scores 3.
  const s = coercionDb(probe("sqrt", ["i32"], "host"));
  assert.equal(textOf(s, "SELECT sqrt(s) FROM c WHERE id = 1"), "host:int");
});

test("coercion: a built-in wins a tie", () => {
  // sin(0): the built-in sin(float) and a host sin(f64) both score 4 — the built-in wins.
  const s = coercionDb(probe("sin", ["f64"], "host"));
  const v = oneVal(s, "SELECT sin(0)");
  assert.equal(v.kind, "f64");
  assert.equal((v as { value: number }).value, 0);
});

test("coercion: tied hosts are ambiguous", () => {
  // (i16, i16) against f(i32, i64) and f(i64, i32): both score 3 — 42725.
  const s = coercionDb(probe("f", ["i32", "i64"], "a"), probe("f", ["i64", "i32"], "b"));
  assert.equal(
    errCodeOf(() => queryOutcome(s, "SELECT f(s, s) FROM c WHERE id = 1")),
    "42725",
  );
});

test("coercion leaves an exact host match alone", () => {
  // An exact host signature is found before the pass runs, even where a built-in would match
  // through a coercion.
  const s = coercionDb(probe("sqrt", ["i64"], "host"));
  assert.equal(textOf(s, "SELECT sqrt(b) FROM c WHERE id = 1"), "host:int");
});
