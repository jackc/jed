// The integrity check (spec/design/integrity-check.md). The damaged fixtures pin the cross-core report
// (spec/fileformat/integrity/*.json, written by the reference spec/fileformat/integrity.rb); every clean
// golden checks clean at both levels; the rest is host-API surface the shared fixtures cannot express:
// 42704, cancellation, truncation, a check beside an open writer, the async API, in-memory and attached
// databases, and the live-only kinds that need damage done after the handle opened (CLAUDE.md §10).
import assert from "node:assert/strict";
import { mkdtempSync, readdirSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { after, test } from "node:test";
import { openDatabase as openAsync } from "../src/async/node.ts";
import { withCancellation } from "../src/cancel.ts";
import { metaChecksum } from "../src/commit_manifest.ts";
import { crc32Ieee } from "../src/crc32.ts";
import { pageCrc } from "../src/format.ts";
import { registerInet } from "../src/hostext/inet.ts";
import {
  attachMemory,
  createDatabase,
  createMemoryDatabase,
  type Database,
  EngineError,
  Environment,
  type HostFunctionSpec,
  type IntegrityReport,
  IntegrityKind,
  IntegritySkipReason,
  intValue,
  openDatabase,
} from "../src/lib.ts";
import { specPath, readTomlTables } from "./tomlmini.ts";

const scratch = mkdtempSync(join(tmpdir(), "jed-integrity-"));
after(() => rmSync(scratch, { recursive: true, force: true }));

const ENC_KEY = { key: new Uint8Array(32).fill(0x4a) };

// The goldens' environment (fileformat_golden.test.ts): the pinned Unicode and time-zone bundles,
// the geo_hash host function the host-function goldens call, the cents host type and cent_val
// function operator_table.jed's cast names, and the inet example extension host_inet_table.jed's
// host types need (host-types.md §11).
const GOLDEN_ENV = registerInet(Environment.builder())
  .loadUnicodeData(new Uint8Array(readFileSync(specPath("collation/fixtures/unicode.jucd"))))
  .loadTimeZoneData(new Uint8Array(readFileSync(specPath("tz/fixtures/tzdata.jtz"))))
  .registerType({
    name: "cents",
    componentId: "jed.test/cents",
    class: "int64",
    input: (text: string): bigint => BigInt(text),
    output: (v: bigint): string => v.toString(),
  })
  .registerFunction({
    name: "cent_val",
    argTypes: ["cents"],
    result: "i64",
    kernel: (_ctx, args) => intValue((args[0] as { int: bigint }).int),
    volatility: "immutable",
    componentId: "jed.test/cent_val",
  })
  .registerFunction({
    name: "geo_hash",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, args) => {
      const a = args[0]!;
      if (a.kind !== "int") throw new Error("strict + resolved i64 arg");
      return intValue(a.int * 10n);
    },
    volatility: "immutable",
    componentId: "com.example/geo_hash",
    semanticVersion: 1,
  })
  .build();

type Contract = Omit<IntegrityReport, "findings" | "ok"> & {
  findings: {
    kind: string;
    database: string;
    object: string | null;
    page: number | null;
    key: string | null;
  }[];
};

// contract is the cross-core part of a report (§4): everything but each finding's detail, keys as hex.
function contract(r: IntegrityReport): Contract {
  return {
    findings: r.findings.map((f) => ({
      kind: f.kind,
      database: f.database,
      object: f.object,
      page: f.page,
      key: f.key === null ? null : Buffer.from(f.key).toString("hex"),
    })),
    truncated: r.truncated,
    skipped: r.skipped,
    pages: r.pages,
    rows: r.rows,
  };
}

let copies = 0;
function copyOf(source: string): string {
  const path = join(scratch, `copy${copies++}.jed`);
  writeFileSync(path, readFileSync(source));
  return path;
}

function sqlstate(code: string): (error: unknown) => boolean {
  return (error) => {
    assert.ok(error instanceof EngineError, String(error));
    assert.equal(error.code(), code);
    return true;
  };
}

// constraints is absent from runs that predate the option (= false).
type Run = {
  level: "quick" | "full";
  max_findings: number;
  constraints?: boolean;
  report: Contract;
};
const FIXTURE_DIR = dirname(specPath("fileformat/integrity/clean.json"));
const GOLDEN_DIR = dirname(specPath("fileformat/fixtures/empty_db.jed"));
const FIXTURES = readdirSync(FIXTURE_DIR)
  .filter((f) => f.endsWith(".json"))
  .sort()
  .map(
    (f) =>
      JSON.parse(readFileSync(join(FIXTURE_DIR, f), "utf8")) as { fixture: string; runs: Run[] },
  );

test("invalid GiST fanout is page_corrupt at both levels", () => {
  for (const name of ["malformed_gist_empty.jed", "malformed_gist_overfull.jed"]) {
    const db = openDatabase(copyOf(join(GOLDEN_DIR, name)), { readOnly: true });
    try {
      for (const level of ["quick", "full"] as const) {
        const { findings } = db.integrityCheck("main", { level });
        assert.equal(findings.length, 1, `${name} ${level}`);
        assert.equal(findings[0]!.kind, "page_corrupt");
        assert.equal(findings[0]!.object, "t_r_gist");
      }
    } finally {
      db.close();
    }
  }
});

test("every damaged fixture reproduces its expected report", () => {
  assert.ok(FIXTURES.length > 0);
  for (const fx of FIXTURES) {
    const db = openDatabase(copyOf(join(FIXTURE_DIR, fx.fixture)), { readOnly: true });
    try {
      for (const run of fx.runs) {
        const r = db.integrityCheck("main", {
          level: run.level,
          maxFindings: run.max_findings,
          constraints: run.constraints ?? false,
        });
        assert.deepEqual(
          contract(r),
          run.report,
          `${fx.fixture} ${run.level} ${run.max_findings} ${run.constraints ?? false}`,
        );
        assert.equal(r.ok, run.report.findings.length === 0 && !run.report.truncated);
        for (const f of r.findings) assert.equal(typeof f.detail, "string");
      }
    } finally {
      db.close();
    }
  }
});

// The goldens the reference rejects or that fail open by design (verify.rb's reject / malformed /
// expected_open_error), and the one whose index is deliberately misordered.
const NOT_CLEAN = (f: string): boolean =>
  f.startsWith("malformed_") ||
  f === "cow_invalid_free_list.jed" ||
  f === "collation_skew_corrupt.jed";

// The full-level skips of a golden opened without the extension it was written with: icase's custom
// key is unknown, so the index over it cannot be derived (host-types.md §2.3, §9).
const GOLDEN_FULL_SKIPS: Record<string, { object: string; reason: string }[]> = {
  "unparsable_gist_expression.jed": [{ object: "addr_g", reason: "unparsable_definition" }],
  "host_layouts_table.jed": [{ object: "s_v", reason: "missing_host_type" }],
  // wordset's GIN opclass (builtin-registration.md §7 step 7e) is the layouts extension's, so its
  // index's terms cannot be derived.
  "host_gin_table.jed": [{ object: "t_s", reason: "missing_host_type" }],
  // Generic host functions recorded by their slots (builtin-registration.md §7 step 7b), none
  // registered.
  "hostfunc_generic_index_table.jed": [
    { object: "t_gen_idx", reason: "missing_host_function" },
    { object: "t_mix_idx", reason: "missing_host_function" },
  ],
};

test("every clean golden checks with no findings at both levels and with constraints", () => {
  const goldens = readdirSync(GOLDEN_DIR).filter((f) => f.endsWith(".jed"));
  let checked = 0;
  for (const name of goldens.sort()) {
    if (NOT_CLEAN(name)) continue;
    const db = openDatabase(copyOf(join(GOLDEN_DIR, name)), {
      readOnly: true,
      environment: GOLDEN_ENV,
      credential: name.startsWith("encrypted_") ? ENC_KEY : undefined,
    });
    try {
      for (const level of ["quick", "full"] as const) {
        const r = db.integrityCheck("main", { level, maxFindings: 0 });
        assert.deepEqual(r.findings, [], `${name} ${level}`);
        // unparsable_definitions skips its unparsed indexes (the test below).
        if (name !== "unparsable_definitions.jed" || level === "quick")
          assert.deepEqual(
            r.skipped,
            level === "full" ? (GOLDEN_FULL_SKIPS[name] ?? []) : [],
            `${name} ${level}`,
          );
        assert.ok(r.ok);
      }
      // full with constraints: no findings; the definition-level skips are the I3 ones plus the
      // unparsed CHECK and the exclusion whose backing index's predicate is unparsed (the test below).
      const r = db.integrityCheck("main", { maxFindings: 0, constraints: true });
      assert.deepEqual(r.findings, [], `${name} constraints`);
      assert.deepEqual(
        r.skipped,
        name === "unparsable_definitions.jed"
          ? [
              { object: "e_r_excl", reason: "unparsable_definition" },
              { object: "p_future_idx", reason: "unparsable_definition" },
              { object: "x_future_idx", reason: "unparsable_definition" },
              { object: "c_v_check", reason: "unparsable_definition" },
              { object: "e_r_excl", reason: "unparsable_definition" },
            ]
          : (GOLDEN_FULL_SKIPS[name] ?? []),
        `${name} constraints`,
      );
    } finally {
      db.close();
    }
    checked++;
  }
  assert.ok(checked > 80, `only ${checked} goldens checked`);

  // collation_skew_corrupt's index is keyed under another version of its collation than the one
  // loaded: full skips its agreement (missing_loaded_data, §3.5) rather than report every entry
  // missing, and quick (no agreement) finds nothing.
  const db = openDatabase(copyOf(specPath("fileformat/fixtures/collation_skew_corrupt.jed")), {
    readOnly: true,
    environment: GOLDEN_ENV,
  });
  try {
    assert.ok(db.integrityCheck("main", { level: "quick" }).ok);
    const full = db.integrityCheck("main");
    assert.deepEqual(full.findings, []);
    assert.deepEqual(full.skipped, [{ object: "t_name_idx", reason: "missing_loaded_data" }]);
  } finally {
    db.close();
  }
});

// The definition-level skips (§3.5) need this binary's parser and an environment, which the reference
// lacks, so no shared fixture expresses them.
test("indexes whose definition or environment cannot be evaluated are skipped", () => {
  const check = (golden: string, environment: Environment): IntegrityReport => {
    const db = openDatabase(copyOf(join(GOLDEN_DIR, golden)), { readOnly: true, environment });
    try {
      assert.deepEqual(db.integrityCheck("main", { level: "quick" }).skipped, [], golden);
      return db.integrityCheck("main", { level: "full" });
    } finally {
      db.close();
    }
  };
  // Stored text a newer jed wrote: tables walk in name order (c, d, e, p, t, x).
  let r = check("unparsable_definitions.jed", GOLDEN_ENV);
  assert.deepEqual(r.findings, []);
  assert.deepEqual(r.skipped, [
    { object: "e_r_excl", reason: "unparsable_definition" },
    { object: "p_future_idx", reason: "unparsable_definition" },
    { object: "x_future_idx", reason: "unparsable_definition" },
  ]);
  // A host function not registered, or registered at another version, than the one the index pinned.
  const geoHash = (semanticVersion: number): Environment =>
    Environment.builder()
      .registerFunction({
        name: "geo_hash",
        argTypes: ["i64"],
        result: "i64",
        kernel: (_ctx, args) => args[0]!,
        volatility: "immutable",
        componentId: "com.example/geo_hash",
        semanticVersion,
      })
      .build();
  for (const env of [new Environment(), geoHash(2)]) {
    r = check("hostfunc_index_table.jed", env);
    assert.deepEqual(r.findings, []);
    assert.deepEqual(r.skipped, [{ object: "t_geo_idx", reason: "missing_host_function" }]);
  }
  r = check("hostfunc_index_table.jed", GOLDEN_ENV);
  assert.deepEqual([r.findings, r.skipped], [[], []]);
  // A generic function's dependency matches by its slots (builtin-registration.md §7 step 7b).
  const gen = (
    name: string,
    argTypes: string[],
    result: string,
    semanticVersion: number,
  ): HostFunctionSpec => ({
    name,
    argTypes,
    result,
    kernel: (_ctx, args) => args[0]!,
    volatility: "immutable",
    componentId: "com.example/gen",
    semanticVersion,
  });
  const gens = (mixVersion: number): Environment =>
    Environment.builder()
      .registerFunction(gen("gen_hash", ["family:integer"], "same_as_input", 1))
      .registerFunction(gen("gen_first", ["anyarray"], "anyelement", 1))
      .registerFunction(gen("gen_mix", ["family:integer", "i64"], "i64", mixVersion))
      .build();
  r = check("hostfunc_generic_index_table.jed", gens(1));
  assert.deepEqual([r.findings, r.skipped], [[], []]);
  r = check("hostfunc_generic_index_table.jed", gens(2));
  assert.deepEqual(r.findings, []);
  assert.deepEqual(r.skipped, [{ object: "t_mix_idx", reason: "missing_host_function" }]);
  // A time zone the index pinned that the environment does not load.
  r = check("timezone_index_table.jed", new Environment());
  assert.deepEqual(r.findings, []);
  assert.deepEqual(r.skipped, [{ object: "t_zone_idx", reason: "missing_loaded_data" }]);
  r = check("timezone_index_table.jed", GOLDEN_ENV);
  assert.deepEqual([r.findings, r.skipped], [[], []]);
});

// A CHECK's definition-level skips (§3.5) under constraints: an unparsed CHECK, an exclusion whose
// backing index's predicate is unparsed, and a CHECK calling a host function the environment does not
// register. The goldens' rows are empty or satisfy their checks.
test("CHECK constraints whose definition or environment cannot be evaluated are skipped", () => {
  const check = (golden: string, environment: Environment): IntegrityReport => {
    const db = openDatabase(copyOf(join(GOLDEN_DIR, golden)), { readOnly: true, environment });
    try {
      return db.integrityCheck("main", { level: "quick", constraints: true });
    } finally {
      db.close();
    }
  };
  let r = check("unparsable_definitions.jed", GOLDEN_ENV);
  assert.deepEqual(r.findings, []);
  assert.deepEqual(r.skipped, [
    { object: "c_v_check", reason: "unparsable_definition" },
    { object: "e_r_excl", reason: "unparsable_definition" },
  ]);
  r = check("hostfunc_check_table.jed", new Environment());
  assert.deepEqual(r.findings, []);
  assert.deepEqual(r.skipped, [{ object: "t_a_check1", reason: "missing_host_function" }]);
  r = check("hostfunc_check_table.jed", GOLDEN_ENV);
  assert.deepEqual([r.findings, r.skipped], [[], []]);
  // The column stage: the domain small's check calls geo_hash, unregistered or registered at another
  // version (builtin-registration.md §7 step 7a); the stored generated column g is read as stored.
  const geoV2 = Environment.builder()
    .registerFunction({
      name: "geo_hash",
      argTypes: ["i64"],
      result: "i64",
      kernel: (_ctx, args) => args[0]!,
      volatility: "immutable",
      componentId: "com.example/geo_hash",
      semanticVersion: 2,
    })
    .build();
  for (const env of [new Environment(), geoV2]) {
    r = check("hostfunc_generated_table.jed", env);
    assert.deepEqual(r.findings, []);
    assert.deepEqual(r.skipped, [{ object: "t.b", reason: "missing_host_function" }]);
  }
  r = check("hostfunc_generated_table.jed", GOLDEN_ENV);
  assert.deepEqual([r.findings, r.skipped], [[], []]);
});

test("every kind and skip reason the check emits is registered", () => {
  const registry = specPath("integrity/findings.toml");
  const kinds = readTomlTables(registry, "finding").map((r) => r.str("kind"));
  const reasons = readTomlTables(registry, "skip").map((r) => r.str("reason"));
  assert.deepEqual(new Set(Object.values(IntegrityKind)), new Set(kinds));
  assert.deepEqual(new Set(Object.values(IntegritySkipReason)), new Set(reasons));
  // The check's own emission sites: every kind passed to add, and every skip reason.
  const source = readFileSync(new URL("../src/integrity.ts", import.meta.url), "utf8");
  const emitted = [...source.matchAll(/(?:this|self)\.add\(\s*(?:\n\s*)?"([a-z_]+)"/g)].map(
    (m) => m[1]!,
  );
  // The constraint pass (§3.4) emits each of its nine kinds.
  for (const k of [
    "not_null_violation",
    "typmod_violation",
    "domain_violation",
    "domain_check_error",
    "check_violation",
    "check_error",
    "unique_violation",
    "foreign_key_violation",
    "exclusion_violation",
  ])
    assert.ok(emitted.includes(k), `constraint kind ${k} is never emitted`);
  emitted.push(...[...source.matchAll(/e\.kind/g)].map(() => "page_out_of_range"));
  emitted.push("page_reached_twice", "overflow_chain_corrupt", "value_undecodable");
  assert.ok(emitted.length > 20);
  for (const k of emitted) assert.ok(kinds.includes(k), `unregistered kind ${k}`);
  const skips = [...source.matchAll(/reason: "([a-z_]+)"/g)].map((m) => m[1]!);
  assert.ok(skips.length >= 2);
  for (const r of skips) assert.ok(reasons.includes(r), `unregistered skip reason ${r}`);
});

function populated(path?: string): Database {
  const db =
    path === undefined
      ? createMemoryDatabase({ pageSize: 1024 })
      : createDatabase(path, { pageSize: 1024, skipFsync: true });
  db.execute("CREATE TABLE t (id i64 PRIMARY KEY, v i32, note text, r i32range)");
  db.execute("CREATE INDEX t_v ON t (v)");
  db.execute("CREATE INDEX t_r ON t USING gist (r)");
  db.execute("CREATE INDEX t_expr ON t ((v + 1))");
  db.execute("CREATE TABLE u (k text PRIMARY KEY, big text)");
  db.execute("CREATE SEQUENCE s");
  db.execute(
    "INSERT INTO t SELECT g, g % 17, 'note ' || g, i32range(g, g + 3) FROM generate_series(1, 400) g",
  );
  db.execute("INSERT INTO u VALUES ('a', repeat('x', 5000)), ('b', repeat('yz', 3000))");
  db.execute("DELETE FROM t WHERE id % 5 = 0");
  db.execute("UPDATE t SET note = note || '!' WHERE id % 7 = 0");
  db.execute("SELECT nextval('s')");
  return db;
}

test("a file database checks clean across commits, beside an open writer", () => {
  const db = populated(join(scratch, "live.jed"));
  try {
    const before = db.integrityCheck("main");
    assert.deepEqual(contract(before).findings, []);
    assert.equal(before.rows, 322);
    // An open write transaction is neither waited for nor seen.
    const w = db.writeSession();
    try {
      w.execute("INSERT INTO t VALUES (1000, 1, 'pending', NULL)");
      const during = db.integrityCheck("main", { level: "full" });
      assert.ok(during.ok);
      assert.equal(during.rows, before.rows);
      w.commit();
    } finally {
      w.close();
    }
    const committed = db.integrityCheck("main");
    assert.ok(committed.ok, JSON.stringify(committed.findings));
    assert.equal(committed.rows, before.rows + 1);
  } finally {
    db.close();
  }
  const back = openDatabase(join(scratch, "live.jed"));
  try {
    assert.ok(back.integrityCheck("main").ok);
  } finally {
    back.close();
  }
});

test("constraint checks resolve domains in the pinned catalog after DDL", () => {
  for (const db of [createMemoryDatabase(), createDatabase(join(scratch, "domain.jed"))]) {
    try {
      db.execute("CREATE DOMAIN positive AS i32 CHECK (VALUE > 0)");
      db.execute("CREATE TABLE amounts (n positive, extras positive[])");
      db.execute("INSERT INTO amounts VALUES (1, '{2,3}')");
      const check = () => {
        const report = db.integrityCheck("main", { constraints: true });
        assert.equal(report.rows, 1);
        assert.deepEqual(report.findings, []);
        assert.deepEqual(report.skipped, []);
      };
      check();
      const writer = db.writeSession();
      try {
        writer.execute("DROP TABLE amounts");
        writer.execute("DROP DOMAIN positive");
        check();
        writer.commit();
      } finally {
        writer.close();
      }
      db.execute("CREATE DOMAIN positive AS text CHECK (VALUE <> '')");
      db.execute("CREATE TABLE labels (v positive)");
      db.execute("INSERT INTO labels VALUES ('new')");
      check();
    } finally {
      db.close();
    }
  }
});

test("in-memory and attached databases check clean; unknown names are 42704", () => {
  const db = populated();
  try {
    const r = db.integrityCheck("main");
    assert.ok(r.ok, JSON.stringify(r.findings));
    // Compaction replaces the byte store; a commit after it writes the next generation.
    db.compact("main");
    assert.ok(db.integrityCheck("main").ok);
    db.execute("INSERT INTO t VALUES (5000, 1, 'after', i32range(1, 2))");
    const after = db.integrityCheck("main");
    assert.ok(after.ok, JSON.stringify(after.findings));
    assert.equal(after.rows, r.rows + 1);
    db.attach("aux", attachMemory());
    db.execute("CREATE TABLE aux.w (id i32 PRIMARY KEY, n text)");
    db.execute("INSERT INTO aux.w SELECT g, 'n' || g FROM generate_series(1, 300) g");
    const aux = db.integrityCheck("aux");
    assert.ok(aux.ok, JSON.stringify(aux.findings));
    assert.equal(aux.rows, 300);
    assert.equal(aux.findings.length, 0);
    assert.throws(() => db.integrityCheck("nope"), sqlstate("42704"));
    assert.throws(() => db.integrityCheck("temp"), sqlstate("42704"));
    assert.throws(() => db.integrityCheck("Main"), sqlstate("42704"));
  } finally {
    db.close();
  }
});

test("cancellation is 57014 and maxFindings truncates to a prefix", () => {
  const swapped = FIXTURES.find((f) => f.fixture === "leaf_keys_swapped.jed")!;
  const db = openDatabase(copyOf(join(FIXTURE_DIR, swapped.fixture)), { readOnly: true });
  try {
    const aborted = new AbortController();
    aborted.abort();
    assert.throws(() => db.integrityCheck("main", { signal: aborted.signal }), sqlstate("57014"));
    // A cancellation requested mid-walk is seen at the next page or row.
    let polls = 0;
    assert.throws(
      () =>
        withCancellation(
          () => ++polls > 5,
          () => db.integrityCheck("main"),
        ),
      sqlstate("57014"),
    );
    const full = db.integrityCheck("main", { maxFindings: 0 });
    assert.ok(full.findings.length > 2);
    assert.equal(full.truncated, false);
    const one = db.integrityCheck("main", { maxFindings: 1 });
    assert.equal(one.truncated, true);
    assert.equal(one.ok, false);
    assert.deepEqual(contract(one).findings, contract(full).findings.slice(0, 1));
    assert.throws(() => db.integrityCheck("main", { maxFindings: -1 }), sqlstate("22023"));
    // The pin is released: the handle still answers queries after a canceled check.
    assert.equal(
      db.integrityCheck("main", { maxFindings: 0 }).findings.length,
      full.findings.length,
    );
  } finally {
    db.close();
  }
});

test("the async API returns the same report across the worker boundary", async () => {
  const fx = FIXTURES.find((f) => f.fixture === "row_rekeyed.jed")!;
  const db = await openAsync(copyOf(join(FIXTURE_DIR, fx.fixture)), { readOnly: true });
  try {
    for (const run of fx.runs) {
      const r = await db.integrityCheck("main", {
        level: run.level,
        maxFindings: run.max_findings,
      });
      assert.ok(r.findings.every((f) => f.key === null || f.key instanceof Uint8Array));
      assert.deepEqual(contract(r), run.report);
      // Under quick this fixture is clean since format v52: the re-keyed row's id column is elided,
      // so the row reads as its new key and only the index (full) disagrees.
      assert.equal(r.ok, run.report.findings.length === 0);
    }
    await assert.rejects(db.integrityCheck("nope"), sqlstate("42704"));
    const aborted = new AbortController();
    aborted.abort();
    await assert.rejects(db.integrityCheck("main", { signal: aborted.signal }), sqlstate("57014"));
  } finally {
    await db.close();
  }
  // The constraints option crosses the worker boundary.
  const cfx = FIXTURES.find((f) => f.fixture === "constraints_broken.jed")!;
  const cdb = await openAsync(copyOf(join(FIXTURE_DIR, cfx.fixture)), { readOnly: true });
  try {
    for (const run of cfx.runs) {
      const r = await cdb.integrityCheck("main", {
        level: run.level,
        maxFindings: run.max_findings,
        constraints: run.constraints ?? false,
      });
      assert.deepEqual(contract(r), run.report);
    }
  } finally {
    await cdb.close();
  }
});

// damage rewrites page `page` of the file at path through f, keeping its page CRC valid when reseal.
function damage(
  path: string,
  ps: number,
  page: number,
  f: (p: Uint8Array) => void,
  reseal: boolean,
): void {
  const bytes = new Uint8Array(readFileSync(path));
  const p = bytes.subarray(page * ps, (page + 1) * ps);
  f(p);
  if (reseal) new DataView(p.buffer, p.byteOffset).setUint32(12, pageCrc(p), false);
  writeFileSync(path, bytes);
}

function metaOf(path: string, ps: number): { slot: number; root: number; freeHead: number } {
  const bytes = new Uint8Array(readFileSync(path));
  const dv = new DataView(bytes.buffer);
  const t0 = dv.getBigUint64(12);
  const t1 = dv.getBigUint64(ps + 12);
  const slot = t1 > t0 ? 1 : 0;
  return { slot, root: dv.getUint32(slot * ps + 20), freeHead: dv.getUint32(slot * ps + 28) };
}

test("damage after open is reported by the live-only kinds", () => {
  const ps = 1024;
  const kinds = (db: Database): string[] =>
    db.integrityCheck("main", { maxFindings: 0 }).findings.map((f) => f.kind);

  // A byte inside the last entry of the catalog tree's root, its CRC resealed: the stored entries are
  // not the snapshot's encoding, and the commit manifest that listed the page no longer matches it.
  const a = join(scratch, "live_catalog.jed");
  let db = populated(a);
  try {
    const { root } = metaOf(a, ps);
    damage(
      a,
      ps,
      root,
      (p) => {
        let last = ps - 1;
        while (p[last] === 0) last--;
        p[last]! ^= 0x01;
      },
      true,
    );
    const got = kinds(db);
    assert.ok(got.includes("catalog_mismatch"), got.join());
    assert.ok(got.includes("manifest_page_mismatch"), got.join());
  } finally {
    db.close();
  }

  // The same page with its checksum broken: catalog_page_corrupt.
  const b = join(scratch, "live_catalog_crc.jed");
  db = populated(b);
  try {
    const { root } = metaOf(b, ps);
    damage(b, ps, root, (p) => (p[ps - 1] ^= 0xff), false);
    const got = kinds(db);
    assert.ok(got.includes("catalog_page_corrupt"), got.join());
  } finally {
    db.close();
  }

  // The pinned generation's meta slot: meta_invalid.
  const c = join(scratch, "live_meta.jed");
  db = populated(c);
  try {
    const { slot } = metaOf(c, ps);
    damage(c, ps, slot, (p) => (p[100] ^= 0xff), false);
    const got = kinds(db);
    assert.deepEqual(got.slice(0, 1), ["meta_invalid"], got.join());
  } finally {
    db.close();
  }

  // A free-list page that no longer verifies: free_list_corrupt.
  const d = join(scratch, "live_free.jed");
  db = populated(d);
  try {
    const { freeHead } = metaOf(d, ps);
    assert.notEqual(freeHead, 0, "the workload leaves a persisted free list");
    damage(d, ps, freeHead, (p) => (p[0] = 2), true);
    const got = kinds(db);
    assert.ok(got.includes("free_list_corrupt"), got.join());
  } finally {
    db.close();
  }
});

// The Ruby reference writes the cow_deferred_* histories by hand (verify.rb DEFERRED_FIXTURES); this
// core must recover the same generation and rows as the Go and Rust cores do and find nothing wrong
// (spec/design/deferred-interior.md §9). Mirrors impl/go TestRemapRubyHistories and impl/rust
// deferred_interior_ruby_histories.
test("deferred-interior histories written by the Ruby reference", () => {
  const pad = (id: number, c: string): string =>
    `row-${String(id).padStart(2, "0")}-${c.repeat(48)}`;
  const count = (db: Database, sql: string): bigint => {
    for (const row of db.query(sql)) {
      const v = row[0]!;
      if (v.kind !== "int") throw new Error(`${sql}: not an integer`);
      return v.int;
    }
    throw new Error(`${sql}: no row`);
  };
  const cases: [string, bigint, [number, string][]][] = [
    [
      "retained",
      2n,
      [
        [40, "y"],
        [41, "x"],
        [70, "x"],
      ],
    ],
    [
      "overwrite",
      3n,
      [
        [40, "z"],
        [41, "x"],
        [70, "x"],
      ],
    ],
    [
      "fold",
      3n,
      [
        [40, "y"],
        [41, "y"],
        [70, "x"],
      ],
    ],
    [
      "retire",
      3n,
      [
        [40, "y"],
        [41, "x"],
        [70, "y"],
      ],
    ],
  ];
  for (const [name, want, rows] of cases) {
    const file = join(GOLDEN_DIR, `cow_deferred_${name}.jed`);
    const db = openDatabase(copyOf(file), { readOnly: true });
    try {
      assert.equal(db.version, want, `${name}: recovered version`);
      assert.equal(count(db, "SELECT count(*) FROM t"), 90n, name);
      assert.equal(count(db, "SELECT sum(id) FROM t"), 4095n, name);
      const wanted = rows.map(([id, c]) => `(id = ${id} AND pad = '${pad(id, c)}')`).join(" OR ");
      assert.equal(count(db, `SELECT count(*) FROM t WHERE ${wanted}`), 3n, `${name}: rows`);
      const r = db.integrityCheck("main", { level: "full", maxFindings: 0, constraints: true });
      assert.deepEqual(r.findings, [], `${name}: integrity`);
    } finally {
      db.close();
    }
  }
  // History (e): the entry carries the new leaf's tag while the retained root's pointer binds the old
  // leaf's, so reading the edited row at all means this core took the tag from the entry.
  const file = join(GOLDEN_DIR, "encrypted_cow_deferred_retained.jed");
  const db = openDatabase(copyOf(file), { readOnly: true, credential: ENC_KEY });
  try {
    assert.equal(db.version, 2n, "encrypted: recovered version");
    assert.equal(count(db, "SELECT count(*) FROM t"), 300n);
    assert.equal(count(db, "SELECT v FROM t WHERE id = 100"), 1001n);
    const r = db.integrityCheck("main", { level: "full", maxFindings: 0, constraints: true });
    assert.deepEqual(r.findings, [], "encrypted: integrity");
  } finally {
    db.close();
  }
});

// The live check's stamp window (manifest-crc32.md §2.1): a relaxed batch's cumulative manifest lists
// pages stamped by each of its commits, and the floor is the other meta slot. Moving that slot's txid
// up past the batch's first commit — a valid meta, untouched pages and entries — leaves a page that
// commit wrote outside the window, which only the stamp can report.
test("the live check takes the stamp window from the floor slot", () => {
  const ps = 512;
  const path = join(scratch, "live_stamp_window.jed");
  const db = createDatabase(path, { pageSize: ps, synchronous: "off", flushIntervalMs: 0 });
  try {
    const txidAt = (slot: number): bigint => {
      const b = readFileSync(path);
      return new DataView(b.buffer, b.byteOffset, b.byteLength).getBigUint64(slot * ps + 12, false);
    };
    db.execute("CREATE TABLE a (id i32 PRIMARY KEY)");
    db.execute("CREATE TABLE b (id i32 PRIMARY KEY)");
    const floor = txidAt(1);
    db.execute("INSERT INTO a VALUES (1)");
    const first = txidAt(0); // a's leaf carries this commit's stamp and every later meta lists it
    db.execute("INSERT INTO b VALUES (1)");
    assert.ok(db.integrityCheck("main").ok);
    assert.ok(first > floor, `the batch's first commit ${first} is not past the floor ${floor}`);
    const image = readFileSync(path);
    const slot = image.subarray(ps, 2 * ps);
    const dv = new DataView(slot.buffer, slot.byteOffset, slot.byteLength);
    dv.setBigUint64(12, first, false);
    dv.setUint32(32, metaChecksum(slot), false);
    writeFileSync(path, image);
    const kinds = db.integrityCheck("main").findings.map((f) => f.kind);
    assert.equal(kinds[0], "manifest_page_mismatch", kinds.join());
  } finally {
    db.close();
  }
});

// Every commit to an in-memory attachment advances its version (integrity-check.md §2), so a commit
// that lands between the check's pin and its capture is seen. The version is observable as the meta
// txid of the attachment's serialized image.
test("in-memory attachment commits advance its version", () => {
  const db = createMemoryDatabase();
  try {
    db.attach("m", attachMemory(), false);
    const txidOf = (): bigint => {
      const image = db.serialize("m");
      return new DataView(image.buffer, image.byteOffset, image.byteLength).getBigUint64(12, false);
    };
    const before = txidOf();
    db.execute("CREATE TABLE m.t (id i32 PRIMARY KEY, v i32)");
    db.execute("INSERT INTO m.t SELECT g, g FROM generate_series(1, 50) g");
    db.execute("UPDATE m.t SET v = v + 1 WHERE id % 2 = 0");
    assert.equal(txidOf(), before + 3n);
    const r = db.integrityCheck("m", { level: "full", maxFindings: 0, constraints: true });
    assert.ok(r.ok, JSON.stringify(r.findings));
    assert.equal(r.rows, 50);
    // A commit to main alone leaves the attachment's version where it was.
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY)");
    assert.equal(txidOf(), before + 3n);
  } finally {
    db.close();
  }
});

const KEY_PAGE = 4096;

function createEncrypted(path: string, fill: number): Database {
  return createDatabase(path, {
    pageSize: KEY_PAGE,
    skipFsync: true,
    credential: { key: new Uint8Array(32).fill(fill) },
  });
}

// A key-block copy planted at rest under a running owner is key_block_mismatch (integrity-check.md
// §3.1); a credential change is not.
test("a key block altered under a live owner is reported", () => {
  const path = join(scratch, "integrity_key_block.jed");
  const db = createEncrypted(path, 1);
  try {
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY, v i32, note text)");
    db.execute("CREATE INDEX t_v ON t (v)");
    db.execute(
      "INSERT INTO t SELECT g, g % 7, repeat('n', g % 300) FROM generate_series(1, 200) g",
    );
    db.execute("CREATE SEQUENCE s");
    const check = (): IntegrityReport => db.integrityCheck("main");
    assert.ok(check().ok, JSON.stringify(check().findings));
    db.changeCredential("main", { key: new Uint8Array(32).fill(2) });
    assert.ok(check().ok, JSON.stringify(check().findings));

    // Another file's key blocks: generation 1, and generation 3 after two changes.
    const otherPath = join(scratch, "integrity_key_block_other.jed");
    const other = createEncrypted(otherPath, 3);
    const page = (image: Uint8Array, n: number): Uint8Array =>
      image.slice(n * KEY_PAGE, (n + 1) * KEY_PAGE);
    const gen1 = page(new Uint8Array(readFileSync(otherPath)), 2);
    for (const k of [4, 5]) other.changeCredential("main", { key: new Uint8Array(32).fill(k) });
    const gen3 = page(new Uint8Array(readFileSync(otherPath)), 2);
    other.close();

    const original = new Uint8Array(readFileSync(path));
    const findings = (p2: Uint8Array, p3: Uint8Array): [string, number | null][] => {
      const image = original.slice();
      image.set(p2, 2 * KEY_PAGE);
      image.set(p3, 3 * KEY_PAGE);
      writeFileSync(path, image);
      return check().findings.map((f) => [f.kind, f.page]);
    };
    const held = page(original, 2);
    // Both copies replaced: the selected copy (page 2 on a tie) is not the held one.
    assert.deepEqual(findings(gen1, gen1), [["key_block_mismatch", 2]]);
    // A newer valid copy at page 3 is the one open would select.
    assert.deepEqual(findings(held, gen3), [["key_block_mismatch", 3]]);
    // Two copies of one generation that differ: no copy can be selected.
    const twin = held.slice();
    twin[40]! ^= 1; // inside the KDF salt
    new DataView(twin.buffer).setUint32(124, crc32Ieee(twin.subarray(0, 124)), false);
    assert.deepEqual(findings(held, twin), [["key_block_mismatch", 2]]);
    // An older or damaged unselected copy is no finding: the held copy is still selected.
    const damaged = held.slice();
    damaged[0]! ^= 1;
    assert.deepEqual(findings(held, damaged), []);
    writeFileSync(path, original);
    assert.ok(check().ok);
  } finally {
    db.close();
  }
});
