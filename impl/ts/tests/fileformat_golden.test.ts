// Golden-file cross-core test (CLAUDE.md §8). The load-bearing honesty test for the
// on-disk format: this core must (a) READ a checked-in golden into the expected catalog
// + rows, and (b) WRITE the same logical database to bytes equal to the golden EXACTLY.
// Because the format is deterministic, rust-bytes == go-bytes == golden == ts-bytes, so
// every core reads the others' output. Goldens are authored at page_size 256 by
// spec/fileformat/verify.rb (the independent Ruby reference).

import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { test } from "node:test";
import { Engine, Environment, execute } from "../src/tooling.ts";
import type { EnvironmentBuilder } from "../src/environment.ts";
import { catStatsBody } from "../src/catalog_tree.ts";
import { residentLeaves } from "../src/file.ts";
import { crc32Ieee, loadEngine, statisticsColumnEntries, toImage } from "../src/format.ts";
import { scalarT } from "../src/types.ts";
import type { HostRows, HostSetKernel } from "../src/host_srf.ts";
import { kernelComposite, kernelType } from "../src/kernel_registry.ts";
import { boolValue, intValue, nullValue, render, textValue, type Value } from "../src/value.ts";
import { specPath } from "./tomlmini.ts";
import { bytesEqual, fillerBytesHex, fillerText } from "./util.ts";

const GOLDEN_PAGE_SIZE = 256;

function fixture(name: string): Uint8Array {
  // Copy into a fresh, zero-offset Uint8Array (Node Buffers can be pool-backed slices).
  return new Uint8Array(readFileSync(specPath(`fileformat/fixtures/${name}`)));
}

// The goldens' environment: jed's pinned production JUCD bundle so the unicode-collated goldens build
// (setDefaultCollation / COLLATE) and read back (the file's reference entry resolves its table from a
// loaded bundle — collation.md §4/§9, slice 3c), and the pinned JTZ bundle for the timezone-index
// golden (environment.md §3).
// It also registers the int64-class host type cents (decimal digits) and the host function
// cent_val(cents) → i64 backing operator_table.jed's cast.
const GOLDEN_ENV = goldenBuilder(true).build();

// goldenBuilder is the golden environment's builder: the bundles and the cents type, and cent_val
// when withCentVal.
function goldenBuilder(withCentVal: boolean): EnvironmentBuilder {
  const b = Environment.builder()
    .loadUnicodeData(new Uint8Array(readFileSync(specPath("collation/fixtures/unicode.jucd"))))
    .loadTimeZoneData(new Uint8Array(readFileSync(specPath("tz/fixtures/tzdata.jtz"))))
    .registerType({
      name: "cents",
      componentId: "jed.test/cents",
      class: "int64",
      input: (text: string): bigint => BigInt(text),
      output: (v: bigint): string => v.toString(),
    });
  if (withCentVal) {
    b.registerFunction({
      name: "cent_val",
      argTypes: ["cents"],
      result: "i64",
      kernel: (_ctx, args: Value[]) => intValue((args[0] as { int: bigint }).int),
      volatility: "immutable",
      componentId: "jed.test/cent_val",
    });
  }
  return b;
}

// GEO_HASH_ENV adds the host function geo_hash (i64 -> i64, component "com.example/geo_hash" at
// semantic version 1) the host-function dependency goldens call.
const GEO_HASH_ENV = GOLDEN_ENV.toBuilder()
  .registerFunction({
    name: "geo_hash",
    argTypes: ["i64"],
    result: "i64",
    kernel: (_ctx, args: Value[]) => {
      const a = args[0]!;
      if (a.kind !== "int") throw new Error("strict + resolved i64 arg");
      return intValue(a.int * 10n);
    },
    volatility: "immutable",
    componentId: "com.example/geo_hash",
    semanticVersion: 1,
  })
  .build();

// GEN_ENV adds the generic host functions hostfunc_generic_index_table.jed calls, each at component
// "com.example/gen", semantic version 1 (builtin-registration.md §7 step 7b): gen_hash(family:integer)
// → same_as_input, gen_first(anyarray) → anyelement and gen_mix(family:integer, i64) → i64. Mirrors
// impl/go's genHash, genFirst and genMix.
const GEN_ENV = GOLDEN_ENV.toBuilder()
  .registerFunction({
    name: "gen_hash",
    argTypes: ["family:integer"],
    result: "same_as_input",
    kernel: (_ctx, args: Value[]) => intValue((args[0] as { int: bigint }).int * 10n),
    volatility: "immutable",
    componentId: "com.example/gen",
    semanticVersion: 1,
  })
  .registerFunction({
    name: "gen_first",
    argTypes: ["anyarray"],
    result: "anyelement",
    kernel: (_ctx, args: Value[]) => {
      const a = args[0]!;
      return a.kind === "array" && a.elements.length > 0 ? a.elements[0]! : nullValue();
    },
    volatility: "immutable",
    componentId: "com.example/gen",
    semanticVersion: 1,
  })
  .registerFunction({
    name: "gen_mix",
    argTypes: ["family:integer", "i64"],
    result: "i64",
    kernel: (_ctx, args: Value[]) =>
      intValue((args[0] as { int: bigint }).int + (args[1] as { int: bigint }).int),
    volatility: "immutable",
    componentId: "com.example/gen",
    semanticVersion: 1,
  })
  .build();

// OPERATOR_ENV is the environment operator_table.jed is built and read in: GOLDEN_ENV, whose cents
// type and cent_val function back the file's cast.
const OPERATOR_ENV = GOLDEN_ENV;

function run(db: Engine, sql: string): void {
  execute(db, sql);
}

// goldenDb is an in-memory handle serializing at the golden page size. The page-backed B-tree's
// fan-out tracks the page size (spec/fileformat/format.md), so the in-memory tree must be built at
// the size it will serialize to.
function goldenDb(env: Environment = GOLDEN_ENV): Engine {
  const db = new Engine(env);
  db.pageSize = GOLDEN_PAGE_SIZE;
  return db;
}

// pkTableDB: CREATE TABLE t (id i32 PRIMARY KEY, v i16) with 20 rows (id 3's v is
// NULL) — enough to span more than one data page at page_size 256.
function pkTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, v i16)");
  for (let i = 1; i <= 20; i++) {
    const v = i === 3 ? "NULL" : `${i * 10}`;
    run(db, `INSERT INTO t VALUES (${i}, ${v})`);
  }
  return db;
}

function oneTableEmptyDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, v i16)");
  return db;
}

function rowCountTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY)");
  run(db, "INSERT INTO t VALUES (1), (2), (3)");
  return db;
}

function statisticsTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE fresh (id i32 PRIMARY KEY, v text)");
  run(db, "CREATE TABLE stale (id i32 PRIMARY KEY, v text)");
  run(db, "INSERT INTO fresh VALUES (1, 'a'), (2, 'a'), (3, 'b'), (4, NULL)");
  run(db, "INSERT INTO stale VALUES (1, 'x'), (2, 'x'), (3, NULL)");
  run(db, "ANALYZE fresh");
  run(db, "ANALYZE stale");
  run(db, "INSERT INTO stale VALUES (4, 'y')");
  return db;
}

// statisticsDecimalTableDB is statistics over a fixed-width numeric(6,2) column (format.md v51): the
// leaf holds 4-byte slots, the statistics entries the self-describing decimal codec. Must match
// verify.rb's STATISTICS_DECIMAL_TABLE.
function statisticsDecimalTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, amt numeric(6,2))");
  run(db, "INSERT INTO t VALUES (1, 1.50), (2, 1.50), (3, 2.25), (4, NULL)");
  run(db, "ANALYZE t");
  return db;
}

// statisticsTermsTableDB is the v42 GIN term statistics golden (statistics.md §4.5): ANALYZE t (tags,
// doc) over 105 rows whose tags truncate to the 100-term list and whose four documents give key and
// value terms. Must match verify.rb's STATISTICS_TERMS_TABLE.
function statisticsTermsTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, tags i32[], doc jsonb)");
  run(
    db,
    "INSERT INTO t SELECT g::i32, ARRAY[g::i32, 0::i32], CASE g " +
      `WHEN 1 THEN '{"a": 1, "b": [true, "x"]}'::jsonb WHEN 2 THEN '{"a": 2}'::jsonb ` +
      `WHEN 3 THEN '[1, "a"]'::jsonb WHEN 4 THEN '"s"'::jsonb END ` +
      "FROM generate_series(1, 105) AS g",
  );
  run(db, "ANALYZE t (tags, doc)");
  return db;
}

// compositePKTableDB has a COMPOSITE primary key (constraints.md §3) — the stored key is
// the concatenation of the members' encodings (4-byte i32 then 2-byte i16,
// encoding.md §2.3). Rows insert in ascending tuple order (the tree shape is
// order-sensitive), with a negative first component and first-component ties broken by
// the second.
function compositePKTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (a i32, b i16, v i16, PRIMARY KEY (a, b))");
  for (const [a, b, v] of [
    [-2, 5, 10],
    [1, 1, 20],
    [1, 2, 30],
    [1, 3, 40],
    [2, 0, 50],
    [2, 1, 60],
    [3, 7, 70],
    [3, 9, 80],
  ]) {
    run(db, `INSERT INTO t VALUES (${a}, ${b}, ${v})`);
  }
  return db;
}

// checkTableDB has CHECK constraints (constraints.md §4) — exercises the v4 catalog check
// list: an auto-named single-column check, an explicitly-named multi-column check, and a
// check whose persisted text exercises the token rendering (string literal with a doubled
// quote, decimal literals, >=/<=), stored in name order
// (price_range < t_b_check < t_note_check).
function checkTableDB(): Engine {
  const db = goldenDb();
  run(
    db,
    "CREATE TABLE t (a int PRIMARY KEY, b int CHECK (b > 0), price numeric(8,2), " +
      "CONSTRAINT price_range CHECK (price >= 0.50 AND price <= 9999.99), note text, " +
      "CHECK (note = 'ok' OR note = 'a''b'))",
  );
  run(
    db,
    "INSERT INTO t VALUES (1, 5, 1.00, 'ok'), (2, NULL, 9999.99, 'a''b'), " +
      "(3, 100, 0.50, 'ok')",
  );
  return db;
}

// indexTableDB has SECONDARY INDEXES (v5 — spec/design/indexes.md): the catalog reshape +
// the index trees. The PK list order (b, a) differs from declaration order (the lifted
// composite-PK narrowing); i_u covers a nullable uuid column holding a NULL (the
// encoding.md §2.2 presence tag in stored index order — NULL last), and the unnamed index
// auto-names to t_a_b_idx. Index records have empty payloads (key only).
function indexTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (a i32, b i32, u uuid, PRIMARY KEY (b, a))");
  run(db, "CREATE INDEX i_u ON t (u)");
  run(db, "CREATE INDEX ON t (a, b)");
  run(
    db,
    "INSERT INTO t VALUES (1, 10, '550e8400-e29b-41d4-a716-446655440000'), " +
      "(2, 10, NULL), (3, 20, '00000000-0000-0000-0000-000000000000')",
  );
  return db;
}

// uniqueTableDB has UNIQUE indexes (v6 — the per-index flags byte, indexes.md §8):
// t_v_key (a UNIQUE constraint's auto-name) over a nullable column holding two NULLs
// (NULLS DISTINCT — both stored), the named two-column constraint wv, a CREATE UNIQUE
// INDEX uq, and the plain index nu (flags 0 beside flags 1).
function uniqueTableDB(): Engine {
  const db = goldenDb();
  run(
    db,
    "CREATE TABLE t (id i32 PRIMARY KEY, v i32, w i32, " +
      "UNIQUE (v), CONSTRAINT wv UNIQUE (w, v))",
  );
  run(db, "CREATE INDEX nu ON t (v)");
  run(db, "CREATE UNIQUE INDEX uq ON t (w)");
  run(db, "INSERT INTO t VALUES (1, 10, 100), (2, NULL, 200), (3, NULL, 300)");
  return db;
}

// exprIndexTableDB has an EXPRESSION index key (v26 — the per-index 0xFFFF sentinel + canonical
// text, indexes.md §6): a plain column index t_email_idx beside the UNIQUE expression index
// t_lower_idx over lower(email). The table is EMPTY (both index trees empty, root 0), so the
// fixture isolates the v26 catalog change. Must match verify.rb's EXPR_INDEX_TABLE.
function exprIndexTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, email text)");
  run(db, "CREATE INDEX ON t (email)");
  run(db, "CREATE UNIQUE INDEX ON t (lower(email))");
  return db;
}

// partialIndexTableDB has PARTIAL index predicates (v27 — the index_flags bit1 + the canonical
// predicate text after index_root_page, indexes.md §9): a plain partial index t_amt_idx and a UNIQUE
// partial index t_uact (both WHERE status = 'active') beside a non-partial t_status_idx (bit1 clear,
// byte-identical to v26). The table is EMPTY (all three trees empty, root 0). Must match verify.rb's
// PARTIAL_INDEX_TABLE.
function partialIndexTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, status text, amt i32)");
  run(db, "CREATE INDEX ON t (amt) WHERE status = 'active'");
  run(db, "CREATE UNIQUE INDEX t_uact ON t (amt) WHERE status = 'active'");
  run(db, "CREATE INDEX ON t (status)");
  return db;
}

// orderedIndexTableDB is the v46 ordered-index-keys fixture (spec/design/indexes.md §11, encoding.md
// §2.16): DESC / NULLS FIRST / DESC NULLS LAST elements (index_flags bit4 + the option bytes, the
// ordered entry slots) beside a plain index. Must match verify.rb's ORDERED_INDEX_TABLE.
function orderedIndexTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, v text, n i32, d decimal)");
  run(db, "CREATE INDEX t_v_desc ON t (v DESC)");
  run(db, "CREATE INDEX t_n_nf ON t (n NULLS FIRST)");
  run(db, "CREATE UNIQUE INDEX t_mix ON t (d DESC NULLS LAST, n)");
  run(db, "CREATE INDEX t_plain ON t (n)");
  run(
    db,
    "INSERT INTO t VALUES (1, 'b', 10, 1.5), (2, NULL, NULL, NULL), (3, 'a', 20, -2), (4, 'ab', NULL, 100)",
  );
  return db;
}

// hostfuncIndexTableDB has a HOST-FUNCTION index dependency (v31 — the index_flags bit2 + the
// persisted dependency list after index_root_page, extensibility.md §8.1): the index t_geo_idx is on
// geo_hash(a), a host scalar function (i64 -> i64), component "com.example/geo_hash" at semantic
// version 1. The table is EMPTY (the tree empty, root 0), so the fixture isolates the v31 catalog
// change. Must match verify.rb's HOSTFUNC_INDEX_TABLE.
function timezoneIndexTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, ts timestamptz)");
  run(
    db,
    "CREATE INDEX t_zone_idx ON t ((ts AT TIME ZONE 'US/Eastern'),(ts AT TIME ZONE 'America/New_York')) WHERE ts IS NOT NULL",
  );
  return db;
}

function hostfuncIndexTableDB(): Engine {
  const db = goldenDb(GEO_HASH_ENV);
  run(db, "CREATE TABLE t (id i64 PRIMARY KEY, a i64)");
  run(db, "CREATE INDEX t_geo_idx ON t (geo_hash(a))");
  return db;
}

// hostfuncCheckTableDB has a HOST-FUNCTION check dependency (v35 — each check entry's check_flags byte
// + the dependency list, extensibility.md §7.1.3): t_a_check calls no host function (flags 0) and
// t_a_check1 calls geo_hash(a) (flags 1 + the list). EMPTY table, so the fixture isolates the v35
// catalog change. Must match verify.rb's HOSTFUNC_CHECK_TABLE.
function hostfuncCheckTableDB(): Engine {
  const db = goldenDb(GEO_HASH_ENV);
  run(db, "CREATE TABLE t (id i64 PRIMARY KEY, a i64 CHECK (a <> 0), CHECK (geo_hash(a) > 0))");
  return db;
}

// hostfuncGeneratedTableDB pins v84 (builtin-registration.md §7 step 7a): a stored generated column
// calling the host function geo_hash records its dependency after the generation text (g), one
// without a host call writes the byte clear (h), and a domain check calling it records its list
// (small). Mirrors impl/go's hostfuncGeneratedTableDB.
function hostfuncGeneratedTableDB(): Engine {
  const db = goldenDb(GEO_HASH_ENV);
  run(db, "CREATE DOMAIN small AS i64 CONSTRAINT small_check CHECK (geo_hash(VALUE) < 100)");
  run(
    db,
    "CREATE TABLE t (id i64 PRIMARY KEY, a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED, " +
      "h i64 GENERATED ALWAYS AS (a + 1) STORED, b small)",
  );
  run(db, "INSERT INTO t (id, a, b) VALUES (1, 3, 4)");
  return db;
}

// hostfuncGenericIndexTableDB pins v85 (builtin-registration.md §7 step 7b): generic host functions
// recorded by their slot spellings — code 27 for gen_hash's family:integer argument and same_as_input
// result, gen_first's anyarray argument and anyelement result, and gen_mix's family:integer argument
// beside its code-26 i64 argument and i64 result. Index t_gen_idx keys gen_hash(a) and gen_first(xs)
// (its list sorted by name: gen_first, then gen_hash), t_mix_idx gen_mix(a, id). EMPTY table, so the
// fixture isolates the v85 catalog change. Mirrors impl/go's hostfuncGenericIndexTableDB.
function hostfuncGenericIndexTableDB(): Engine {
  const db = goldenDb(GEN_ENV);
  run(db, "CREATE TABLE t (id i64 PRIMARY KEY, a i32, xs i64[])");
  run(db, "CREATE INDEX t_gen_idx ON t (gen_hash(a), gen_first(xs))");
  run(db, "CREATE INDEX t_mix_idx ON t (gen_mix(a, id))");
  return db;
}

// fkTableDB has FOREIGN KEY constraints (v11 — spec/design/constraints.md §6): pins the catalog
// foreign-key list. Parent `p` (a PK + two UNIQUE constraints, the FK targets); child `c` with
// four FKs covering every shape — a named FK to the UNIQUE column (c_code_fk), a self-reference to
// the PK (c_mgr_fkey), an auto-named FK to the PK (c_pid_fkey), and an auto-named COMPOSITE FK
// (MATCH FULL). Their action bytes collectively pin every v30 action code and the v40 match_full
// bit, and match the Ruby FK_TABLE fixture.
function fkTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE p (pid i32 PRIMARY KEY, code i32 UNIQUE, a i32, b i32, UNIQUE (a, b))");
  run(db, "INSERT INTO p VALUES (1, 100, 10, 20), (2, 200, 30, 40)");
  run(
    db,
    "CREATE TABLE c (id i32 PRIMARY KEY, pid i32, pcode i32, x i32, y i32, mgr i32, " +
      "FOREIGN KEY (pid) REFERENCES p (pid) ON DELETE RESTRICT, " +
      "CONSTRAINT c_code_fk FOREIGN KEY (pcode) REFERENCES p (code) ON DELETE SET NULL, " +
      "FOREIGN KEY (x, y) REFERENCES p (a, b) MATCH FULL ON DELETE CASCADE ON UPDATE SET DEFAULT, " +
      "FOREIGN KEY (mgr) REFERENCES c (id))",
  );
  run(db, "INSERT INTO c VALUES (10, 1, 100, 10, 20, NULL), (11, 2, 200, 30, 40, 10)");
  return db;
}

// arrayTableDB has ARRAY (T[]) columns (v10 — spec/design/array.md): pins the catalog array-column
// entry (type_code 15 + the element-type descriptor, §3) and the compact value body (§4). An
// i32[] (fixed-width elements: no per-element length prefix) and a text[]; row 2 has an EMPTY
// array (ndim=0), row 3 a NULL element (the HAS_NULLS bitmap) and a whole-value NULL array (the
// lone 0x01 tag). Must match the Ruby reference's ARRAY_TABLE (spec/fileformat/verify.rb).
function arrayTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, xs i32[], tags text[])");
  run(db, "INSERT INTO t VALUES (1, ARRAY[10, 20, 30], ARRAY['a', 'b'])");
  run(db, "INSERT INTO t VALUES (2, '{40,50}', '{}')");
  run(db, "INSERT INTO t VALUES (3, ARRAY[1, NULL, 3], NULL)");
  // Row 4 pins the §12 shapes: a 2-D i32[] and a custom-lower-bound text[] (the lb i32 field).
  run(db, "INSERT INTO t VALUES (4, ARRAY[ARRAY[10,20],ARRAY[30,40]], '[2:3]={x,y}')");
  return db;
}

// rangeTableDB has RANGE columns (v15 — spec/design/ranges.md): pins the catalog range-column entry
// (type_code 17 + the one-byte element descriptor, §3) and the compact value body (the flags byte +
// present bound bodies, §4). Two discrete range columns — an i32range and an i64range — over rows
// exercising every flags bit and the canonical-`[)` storage: a finite `[)`, an inclusive-upper
// literal that canonicalizes (`[1,5]` → `[1,6)`), the EMPTY range, infinite bounds (lower-only,
// both), a NULL range, an exclusive-lower literal with infinite upper (`(5,)` → `[6,)`), and a
// singleton (`[1,1]` → `[1,2)`). Must match the Ruby reference's RANGE_TABLE (spec/fileformat/verify.rb).
function rangeTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, r i32range, br i64range)");
  run(db, "INSERT INTO t VALUES (1, '[1,5)', '[10,20)')");
  run(db, "INSERT INTO t VALUES (2, '[1,5]', NULL)");
  run(db, "INSERT INTO t VALUES (3, 'empty', '(,100)')");
  run(db, "INSERT INTO t VALUES (4, '(,)', '(5,)')");
  run(db, "INSERT INTO t VALUES (5, NULL, '[1,1]')");
  return db;
}

// rangePkTableDB: an i32range PRIMARY KEY — the first CONTAINER key (encoding.md §2.11). The
// range-bounds key (empty/±∞/inclusivity framing around the i32 element key) lands in the key slot.
// Rows are inserted in ASCENDING range_total_cmp order to match verify.rb's ascending-key tree builder.
function rangePkTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (k i32range PRIMARY KEY, v i32)");
  run(db, "INSERT INTO t VALUES ('empty', 0)");
  run(db, "INSERT INTO t VALUES ('(,5)', 1)");
  run(db, "INSERT INTO t VALUES ('(,)', 2)");
  run(db, "INSERT INTO t VALUES ('[1,5)', 3)");
  run(db, "INSERT INTO t VALUES ('[2,4)', 4)");
  run(db, "INSERT INTO t VALUES ('[2,)', 5)");
  return db;
}

// arrayPkTableDB: an i32[] PRIMARY KEY — the SECOND container key (encoding.md §2.14), the first
// whose key length varies with the element count. Rows are inserted in ASCENDING array_total_cmp
// order (empty, shorter-prefix, element-wise, NULL element last). Pins array_pk_table.jed cross-core.
function arrayPkTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE k (key i32[] PRIMARY KEY, v i32)");
  run(db, "INSERT INTO k VALUES ('{}', 40)");
  run(db, "INSERT INTO k VALUES ('{1,2}', 20)");
  run(db, "INSERT INTO k VALUES ('{1,2,3}', 10)");
  run(db, "INSERT INTO k VALUES ('{1,NULL}', 50)");
  run(db, "INSERT INTO k VALUES ('{2}', 60)");
  return db;
}

// ginArrayTableDB has a GIN inverted index (v13 — the per-index index_kind byte, spec/design/gin.md):
// i_nums_gin over an i32[] column (kind 1) beside an ordinary ordered index i_n over a scalar
// column (kind 0 — a btree index cannot sit on the array column). Rows exercise term dedup (row 2's
// duplicate 20), an empty and a NULL whole-value array (rows 3/4 → no entries), and a NULL element
// (row 5). Rows are inserted before the indexes so each builds via the sorted-bulk path, matching
// the Ruby reference's GIN_ARRAY_TABLE.
function ginArrayTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, nums i32[], n i32)");
  run(
    db,
    "INSERT INTO t VALUES (1, '{10,20,30}', 1), (2, '{20,20,40}', 2), (3, '{}', 3), (4, NULL, 4), (5, '{10,NULL,50}', 5)",
  );
  run(db, "CREATE INDEX i_n ON t (n)");
  run(db, "CREATE INDEX i_nums_gin ON t USING gin (nums)");
  return db;
}

// The common tag spans several gap runs. The other tags force
// GIN leaf splits and pin the shortened separators at 256 bytes.
function ginGapTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id bigint PRIMARY KEY, tags bigint[])");
  run(db, "INSERT INTO t SELECT g, ARRAY[0::bigint, g % 32] FROM generate_series(1,128) g");
  run(db, "CREATE INDEX i_tags_gin ON t USING gin (tags)");
  return db;
}

// gistRangeTableDB has a GiST index over an i32range column (kind 2, v20 — spec/design/gist.md
// GX1): pins the index_kind = 2 byte and the persisted R-tree (page types 5/6). 6 bounded [) ranges
// + one empty range and 90 more rows take several levels. Row
// 8's NULL range is not indexed. Mirrors the Ruby reference GIST_RANGE_TABLE.
function gistRangeTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, r i32range)");
  run(
    db,
    "INSERT INTO t VALUES (1, '[1,5)'), (2, '[10,20)'), (3, '[3,8)'), (4, '[100,200)'), (5, '[50,60)'), (6, '[15,25)'), (7, 'empty'), (8, NULL)",
  );
  run(
    db,
    "INSERT INTO t SELECT g::i32, i32range(g::i32 * 10, g::i32 * 10 + 5) FROM generate_series(101, 190) g",
  );
  run(db, "CREATE INDEX t_r_gist ON t USING gist (r)");
  return db;
}

// gistScalarTableDB has a GiST index over a SCALAR i32 column — the scalar `=` opclass (kind 2, v20
// — spec/design/gist.md GX2): pins the scalar bounding-key bytes ([min,max] over the
// order-preserving key encoding, distinguished from a range bound by the column's catalog type). 8
// rows with duplicate room numbers and 90 more rows take several levels. Row 9's NULL is not
// indexed. Mirrors the Ruby reference GIST_SCALAR_TABLE.
function gistScalarTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, room i32)");
  run(
    db,
    "INSERT INTO t VALUES (1, 10), (2, 20), (3, 10), (4, 30), (5, 20), (6, 40), (7, 10), (8, 50), (9, NULL)",
  );
  run(db, "INSERT INTO t SELECT g::i32, (g % 5)::i32 * 10 FROM generate_series(101, 190) g");
  run(db, "CREATE INDEX t_room_gist ON t USING gist (room)");
  return db;
}

// Two v90 expression keys with a plain key between them and a partial predicate.
function gistExpressionTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, lo i32, hi i32)");
  run(db, "INSERT INTO t VALUES (1,9,1), (2,10,17), (3,3,5), (4,1,8), (5,6,8), (6,11,14)");
  run(db, "CREATE INDEX t_g ON t USING gist ((hi - lo), id, i32range(lo, hi)) WHERE id > 1");
  return db;
}

// gistExcludeTableDB has an EXCLUDE constraint (v21 — spec/design/gist.md §7/§8, GX3): pins the
// per-table exclusion catalog list (name + backing index name + the (column, operator) element
// vector) AND a MULTI-COLUMN GiST index whose leaf bound is a scalar [min,max] room component
// concatenated with a range during component. 7 indexed rows fill it with a bulk build and 90 more
// edit it row by row. Row 8's NULL room is exempt (not indexed). Mirrors the Ruby reference
// GIST_EXCLUDE_TABLE.
function gistExcludeTableDB(): Engine {
  const db = goldenDb();
  run(
    db,
    "CREATE TABLE booking (id i32 PRIMARY KEY, room i32, during i32range, " +
      "EXCLUDE USING gist (room WITH =, during WITH &&))",
  );
  run(
    db,
    "INSERT INTO booking VALUES (1, 101, '[10,20)'), (2, 101, '[20,30)'), " +
      "(3, 102, '[10,20)'), (4, 102, '[30,40)'), (5, 103, '[10,20)'), " +
      "(6, 104, '[50,60)'), (7, 105, '[1,5)'), (8, NULL, '[10,20)')",
  );
  run(
    db,
    "INSERT INTO booking SELECT g::i32, 100 + (g * 7 % 4)::i32, i32range((g * 37 % 90)::i32 * 10 + 100, " +
      "(g * 37 % 90)::i32 * 10 + 105) FROM generate_series(101, 190) g",
  );
  return db;
}

// excludeFollowonTableDB pins the v45 exclusion follow-ons (spec/design/gist.md §7.1/§7.2): an
// EXCLUDE USING btree whose backing index is an ordered, non-unique two-column B-tree, beside a
// partial EXCLUDE USING gist … WHERE (b > 0) whose GiST index carries the predicate and holds only
// rows 1 and 4. Mirrors the Ruby reference EXCLUDE_FOLLOWON_TABLE.
function excludeFollowonTableDB(): Engine {
  const db = goldenDb();
  run(
    db,
    "CREATE TABLE t (id i32 PRIMARY KEY, a i32, c text, span i32range, b i32, " +
      "EXCLUDE USING btree (a WITH =, c WITH =), " +
      "EXCLUDE USING gist (span WITH &&) WHERE (b > 0))",
  );
  run(
    db,
    "INSERT INTO t VALUES (1, 1, 'x', '[1,5)', 1), (2, 1, 'y', '[1,5)', 0), " +
      "(3, 2, 'x', '[3,8)', NULL), (4, NULL, 'x', '[10,20)', 2), (5, 1, NULL, '[2,4)', -1)",
  );
  return db;
}

// gistFollowonTableDB is the v65 GiST follow-ons golden (spec/design/gist.md §5.1): a standalone
// partial GiST index over a range column beside a plain scalar GiST index (Ruby GIST_FOLLOWON_TABLE).
function gistFollowonTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, room i32, span i32range, live boolean)");
  run(
    db,
    "INSERT INTO t VALUES (1, 7, '[1,5)', true), (2, 7, '[3,8)', false), " +
      "(3, NULL, '[10,20)', true), (4, 9, NULL, true), (5, 9, '[2,4)', NULL)",
  );
  run(db, "CREATE INDEX t_room_gist ON t USING gist (room)");
  run(db, "CREATE INDEX t_span_live ON t USING gist (span) WHERE live");
  return db;
}

// ginUuidTableDB has a GIN index over a uuid[] column (kind 1) — the non-integer GIN element-type
// golden (spec/design/gin.md §3/§4): each GIN term is the element's 16-byte uuid-raw16 key encoding,
// so entries are encode_uuid(term) ‖ storage_key (empty payload). Rows mirror ginArrayTableDB: term
// dedup (row 2's duplicate bb), an empty and a NULL whole-value array (rows 3/4 → no entries), and a
// NULL element (row 5). An ordinary ordered index i_n sits beside it (kind 0).
function ginUuidTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, tags uuid[], n i32)");
  run(
    db,
    "INSERT INTO t VALUES " +
      "(1, '{00000000-0000-0000-0000-0000000000aa,00000000-0000-0000-0000-0000000000bb,00000000-0000-0000-0000-0000000000cc}', 1), " +
      "(2, '{00000000-0000-0000-0000-0000000000bb,00000000-0000-0000-0000-0000000000bb,00000000-0000-0000-0000-0000000000dd}', 2), " +
      "(3, '{}', 3), " +
      "(4, NULL, 4), " +
      "(5, '{00000000-0000-0000-0000-0000000000aa,NULL,00000000-0000-0000-0000-0000000000ee}', 5)",
  );
  run(db, "CREATE INDEX i_n ON t (n)");
  run(db, "CREATE INDEX i_tags_gin ON t USING gin (tags)");
  return db;
}

// ginFloatTableDB has gIN indexes over f64[] and f32[] columns (kind 1) — the float GIN element golden
// (spec/design/gin.md §2/§4): each GIN term is the element's canonicalizing float-order-preserving
// key (encoding.md §2.8), so -0 and +0 share a term (row 1's tags) and every NaN is ONE term (row
// 2), while the stored values keep -0's sign bit. Rows 3/4 hold an empty and a NULL whole-value
// array (no entries) and row 5 NULL elements + a duplicate. An ordered index i_n sits beside them.
function ginFloatTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, tags f64[], r f32[], n i32)");
  run(
    db,
    "INSERT INTO t VALUES " +
      "(1, '{1.5,-0,0}', '{-0,0.5}', 1), (2, '{NaN,Infinity,NaN}', '{NaN}', 2), " +
      "(3, '{}', NULL, 3), (4, NULL, '{}', 4), " +
      "(5, '{-Infinity,NULL,-2.5}', '{100.25,NULL,100.25}', 5)",
  );
  run(db, "CREATE INDEX i_n ON t (n)");
  run(db, "CREATE INDEX i_tags_gin ON t USING gin (tags)");
  run(db, "CREATE INDEX i_r_gin ON t USING gin (r)");
  return db;
}

// ginIntervalTableDB has a GIN index over an interval[] column (kind 1) — the interval GIN element
// golden (spec/design/gin.md §2/§4): each GIN term is the element's 16-byte interval-span-i128 key
// (encoding.md §2.10), so row 1's span-equal 1 mon / 30 days / 720:00:00 are ONE term and row 2's
// duplicate -1 day one more, while the stored values keep their own fields. Rows 3/4 hold an empty
// and a NULL whole-value array (no entries) and row 5 a NULL element. An ordered index i_n sits
// beside it.
function ginIntervalTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, v interval[], n i32)");
  run(
    db,
    "INSERT INTO t VALUES " +
      "(1, '{1 mon,30 days,720:00:00}', 1), (2, '{-1 day,1 sec,-1 day}', 2), (3, '{}', 3), " +
      "(4, NULL, 4), (5, '{100 years,NULL,-1 mon}', 5)",
  );
  run(db, "CREATE INDEX i_n ON t (n)");
  run(db, "CREATE INDEX i_v_gin ON t USING gin (v)");
  return db;
}

// ginTextTableDB has a GIN index over a text[] column (the text GIN element golden, spec/design/gin.md
// §4.2): each term is the element's C text key; a duplicate, the empty string, a two-byte character,
// NULL elements, and empty / NULL arrays. An ordered index i_n sits beside it.
function ginTextTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, tags text[], n i32)");
  run(
    db,
    "INSERT INTO t VALUES " +
      "(1, '{red,blue,red}', 1), (2, '{\"\",é,NULL}', 2), (3, '{}', 3), " +
      "(4, NULL, 4), (5, '{\"a b\",red}', 5)",
  );
  run(db, "CREATE INDEX i_n ON t (n)");
  run(db, "CREATE INDEX i_tags_gin ON t USING gin (tags)");
  return db;
}

// ginDecimalByteaTableDB has GIN indexes over a decimal[] and a bytea[] column (the decimal / bytea
// GIN element golden, spec/design/gin.md §4.3): 1.5 and 1.50 are one decimal term, a duplicate bytea
// one entry, an embedded 0x00 and the empty bytea are terms, NULL elements and empty / NULL arrays have
// none. An ordered index i_n sits beside them.
function ginDecimalByteaTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, d decimal[], b bytea[], n i32)");
  run(
    db,
    "INSERT INTO t VALUES (1, '{1.5,2,1.50}', ARRAY['\\x61'::bytea, '\\x61'::bytea], 1), " +
      "(2, '{-7,0.00,NULL}', ARRAY['\\x00ff'::bytea, '\\x'::bytea, NULL], 2), " +
      "(3, '{}', '{}', 3), (4, NULL, NULL, 4), (5, '{100,1.5}', ARRAY['\\x0000'::bytea], 5)",
  );
  run(db, "CREATE INDEX i_n ON t (n)");
  run(db, "CREATE INDEX i_d_gin ON t USING gin (d)");
  run(db, "CREATE INDEX i_b_gin ON t USING gin (b)");
  return db;
}

// ginJsonbTableDB has a GIN index over a jsonb column (kind 1, the jsonb_ops opclass — spec/design/
// gin.md §2.1/§4.1): keys at two levels, an array string element (a KEY term) beside a member string
// value (a STRING term), 1.5/1.50 as ONE number term, a top-level string, `{}` and a SQL NULL (no
// entries), and a negative number. An ordered index i_n sits beside it.
// ginMultiTableDB is the v47 multi-column GIN golden (gin.md §4.4): every entry is column_tag ‖ term ‖
// storage key over an i32[] and a jsonb column; NULL and empty values contribute nothing.
function ginMultiTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, nums i32[], doc jsonb)");
  run(
    db,
    `INSERT INTO t VALUES (1, '{1,2}', '{"a": 1}'), (2, '{2,2}', NULL), (3, NULL, '["x"]'), (4, '{}', '{}')`,
  );
  run(db, "CREATE INDEX i_multi_gin ON t USING gin (nums, doc)");
  return db;
}

function ginJsonbTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, doc jsonb, n i32)");
  run(db, "CREATE INDEX i_n ON t (n)");
  run(db, "CREATE INDEX i_doc_gin ON t USING gin (doc)");
  run(
    db,
    "INSERT INTO t VALUES " +
      `(1, '{"a": 1, "b": [true, null, "x"], "c": {"d": "e"}}', 1), ` +
      `(2, '["x", 1.5, 1.50, false, {"a": 2}]', 2), (3, '"x"', 3), (4, '{}', 4), (5, NULL, 5), ` +
      "(6, '-0.001', 6)",
  );
  return db;
}

// nopkTableDB has no primary key — exercises the stored synthetic i64 rowid key.
function nopkTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE r (a i16, b i64)");
  for (const [a, b] of [
    [7, 70],
    [8, 80],
    [9, 90],
  ]) {
    run(db, `INSERT INTO r VALUES (${a}, ${b})`);
  }
  return db;
}

// tallTreeDB's wide text padding forces a HEIGHT-2 tree (an interior node whose children are
// themselves interior nodes) at page_size 256 — exercises interior-of-interior child pointers and
// post-order page allocation across a deeper tree (spec/fileformat/format.md).
function tallTreeDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, pad text)");
  for (let i = 1; i <= 18; i++) {
    const pad = `row-${String(i).padStart(2, "0")}-${"x".repeat(48)}`;
    run(db, `INSERT INTO t VALUES (${i}, '${pad}')`);
  }
  return db;
}

// maxSepTableDB pins degenerate interior fan-out (format.md "Interior node" / "Fan-out";
// bplus-reshape.md §4.2): a secondary index over near-RECORD_MAX(0) text keys — each 112-byte entry
// key packs two per index leaf, and two separators overflow an interior page, so the second leaf
// split takes the pinned N = 2 → m = 1 interior split and leaves a legal N = 0 interior on disk.
// The table rows externalize their (incompressible filler64) text. Must match verify.rb's
// MAX_SEP_TABLE and Rust's max_sep_table_db.
function maxSepTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE m (id i32 PRIMARY KEY, s text)");
  run(db, "CREATE INDEX i_s ON m (s)");
  const tail = fillerText(104);
  for (let i = 0; i < 6; i++) {
    const s = String.fromCharCode(65 + i) + tail; // 'A' + i
    run(db, `INSERT INTO m VALUES (${i + 1}, '${s}')`);
  }
  return db;
}

// textTableDB has a text column — exercises the value codec's text branch (u16 length +
// UTF-8 bytes): the empty string, an embedded quote, a 2-byte char (é), a NULL text value,
// and a 4-byte astral char (😀). The PK stays i32 (no text key this slice).
function textTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, s text)");
  run(db, "INSERT INTO t VALUES (1, 'alice')");
  run(db, "INSERT INTO t VALUES (2, '')");
  run(db, "INSERT INTO t VALUES (3, 'O''Brien')");
  run(db, "INSERT INTO t VALUES (4, 'café')");
  run(db, "INSERT INTO t VALUES (5, NULL)");
  run(db, "INSERT INTO t VALUES (6, '😀')");
  return db;
}

// varcharTableDB has a bounded varchar(5) column beside an unbounded text column — the v22
// text-column u32 varchar_max_len typmod slot (spec/design/types.md §15). Stored values are within
// the limit. Must match verify.rb's VARCHAR_TABLE.
function varcharTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, code varchar(5), note text)");
  run(db, "INSERT INTO t VALUES (1, 'alice', 'hi')");
  run(db, "INSERT INTO t VALUES (2, 'ab', NULL)");
  run(db, "INSERT INTO t VALUES (3, '', 'long note text')");
  return db;
}

// boolTableDB has a boolean column — exercises the value codec's boolean branch (a single
// bool-byte, 0x00 false / 0x01 true) plus a NULL boolean. The PK stays i32 (the boolean
// PRIMARY KEY case is boolPkTableDB).
function boolTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, flag boolean)");
  run(db, "INSERT INTO t VALUES (1, TRUE)");
  run(db, "INSERT INTO t VALUES (2, FALSE)");
  run(db, "INSERT INTO t VALUES (3, NULL)");
  return db;
}

// boolPkTableDB has a boolean PRIMARY KEY (the second golden with a NON-integer stored key,
// after uuid) — the bool-byte key encoding (bare 1 byte 0x00 false / 0x01 true, no presence
// tag since a PK is NOT NULL, spec/design/encoding.md §2.9), plus a nullable boolean value
// column. Rows go in via INSERT and the store sorts them into key (byte) order: false (0x00)
// then true (0x01). Must match spec/fileformat/verify.rb's BOOL_PK_TABLE.
function boolPkTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (k boolean PRIMARY KEY, v boolean)");
  run(db, "INSERT INTO t VALUES (FALSE, TRUE)");
  run(db, "INSERT INTO t VALUES (TRUE, NULL)");
  return db;
}

// textPkTableDB is the first golden with a VARIABLE-WIDTH non-integer stored key — the
// text-terminated-escape encoding (encoding.md §2.4). The store sorts rows into key (code-point /
// byte) order: "" < "Zeta"(0x5A) < "apple"(0x61) < "banana"(0x62) < "é"(0xC3). Must match
// spec/fileformat/verify.rb's TEXT_PK_TABLE.
function textPkTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (k text PRIMARY KEY, v i32)");
  run(db, "INSERT INTO t VALUES ('', 4)");
  run(db, "INSERT INTO t VALUES ('Zeta', NULL)");
  run(db, "INSERT INTO t VALUES ('apple', 2)");
  run(db, "INSERT INTO t VALUES ('banana', 3)");
  run(db, "INSERT INTO t VALUES ('é', 5)");
  return db;
}

// byteaPkTableDB is the bytea-terminated-escape key encoding (encoding.md §2.6) — like text but
// over raw bytes, so the embedded-0x00 escape is exercised. The store sorts into unsigned-byte
// (key) order: '' < \x00 < \x61 < \x6100ff62 < \x6161 < \x62. Must match BYTEA_PK_TABLE.
function byteaPkTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (k bytea PRIMARY KEY, v i32)");
  run(db, "INSERT INTO t VALUES ('\\x', 5)");
  run(db, "INSERT INTO t VALUES ('\\x00', 6)");
  run(db, "INSERT INTO t VALUES ('\\x61', 1)");
  run(db, "INSERT INTO t VALUES ('\\x6100ff62', 4)");
  run(db, "INSERT INTO t VALUES ('\\x6161', 2)");
  run(db, "INSERT INTO t VALUES ('\\x62', 3)");
  return db;
}

// decimalPkTableDB is the first golden with a VARIABLE-WIDTH SIGNED stored key — the
// decimal-order-preserving encoding (encoding.md §2.5). The store sorts into numeric (= key)
// order: -2.5 < -0.5 < 0 < 0.25 < 1.5 < 10 < 100.50; "100.50" stores scale 2 in its value body
// but normalizes in the key. Must match spec/fileformat/verify.rb's DECIMAL_PK_TABLE.
function decimalPkTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (k decimal PRIMARY KEY, v i32)");
  run(db, "INSERT INTO t VALUES (-2.5, 6)");
  run(db, "INSERT INTO t VALUES (-0.5, 5)");
  run(db, "INSERT INTO t VALUES (0, 4)");
  run(db, "INSERT INTO t VALUES (0.25, 1)");
  run(db, "INSERT INTO t VALUES (1.5, 2)");
  run(db, "INSERT INTO t VALUES (10, 3)");
  run(db, "INSERT INTO t VALUES (100.50, 7)");
  return db;
}

// decimalTableDB has a decimal column — exercises the value codec's decimal branch (flags +
// u16 scale + u16 ndigits + base-10^4 groups) and the catalog typmod: an unconstrained numeric
// column `d` and a constrained numeric(10,2) column `m` (values already at scale 2, a no-op
// coercion). Covers positive, negative, zero, a multi-group coefficient, and a NULL.
function decimalTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, d numeric, m numeric(10,2))");
  run(
    db,
    "INSERT INTO t VALUES (1, 1.50, 1.50), (2, -12345.6789, -12.34), " +
      "(3, 0.00, 0.00), (4, 100000000.000001, 100.00), (5, NULL, NULL)",
  );
  return db;
}

// decimalFixedTableDB is fixed-width stored numeric(p,s) (format.md v51): a 2-byte numeric(4,2), a
// 4-byte numeric(9,0), and an 8-byte numeric(18,6) slot column beside a numeric(19,2) column, which
// keeps the variable-width codec. Each column's extremes, zero, a NULL, and a second leaf.
function decimalFixedTableDB(): Engine {
  const db = goldenDb();
  run(
    db,
    "CREATE TABLE t (id i32 PRIMARY KEY, a numeric(4,2), b numeric(9,0), c numeric(18,6), " +
      "w numeric(19,2))",
  );
  run(
    db,
    "INSERT INTO t VALUES " +
      "(1, 99.99, 999999999, 999999999999.999999, 99999999999999999.99), " +
      "(2, -99.99, -999999999, -999999999999.999999, -99999999999999999.99), " +
      "(3, 0.00, 0, 0.000000, 0.00), (4, 0.01, 1, 0.000001, 0.01), " +
      "(5, NULL, NULL, NULL, NULL), (6, -0.50, -42, -1.500000, NULL)",
  );
  for (let i = 7; i <= 18; i++) {
    const frac = String(i).padStart(3, "0");
    run(db, `INSERT INTO t VALUES (${i}, ${i}.25, ${i * 1000}, ${i * 7}.000${frac}, ${i}.00)`);
  }
  return db;
}

// decimalWideTableDB: v61 wide and signed-scale numeric(p,s) (spec/fileformat/verify.rb
// DECIMAL_WIDE_TABLE): 16-byte slots at ±(10^38 − 1) and the 2^63/2^64 edges, negative and
// above-precision scales in slots, a variable-width numeric(39,2), and signed-scale typmods on a
// composite field, an array element and a domain. Integer literals past i64 are written as decimals.
function decimalWideTableDB(): Engine {
  const db = goldenDb();
  db.pageSize = goldenPageSizeOf("decimal_wide_table.jed");
  run(db, "CREATE TYPE c AS (h numeric(4,-1), hs numeric(3,-2)[])");
  run(db, "CREATE DOMAIN dw AS numeric(20,-1)");
  run(
    db,
    "CREATE TABLE t (id i32 PRIMARY KEY, a numeric(38,0), b numeric(38,10), d numeric(25,-3), " +
      "h numeric(3,-2), f numeric(2,5), v numeric(39,2))",
  );
  run(db, "CREATE TABLE u (id i32 PRIMARY KEY, x c, g dw)");
  const n38 = "9".repeat(38);
  const b = `${"9".repeat(28)}.${"9".repeat(10)}`;
  const d = `${"9".repeat(25)}000.0`;
  const v = `${"9".repeat(37)}.99`;
  run(
    db,
    `INSERT INTO t VALUES (1, ${n38}.0, ${b}, ${d}, 99900, 0.00099, ${v}), ` +
      `(2, -${n38}.0, -${b}, -${d}, -99900, -0.00099, -${v}), (3, 0, 0, 0, 0, 0, 0), ` +
      "(4, 1, 0.0000000001, 1000, 100, 0.00001, 0.01), (5, NULL, NULL, NULL, NULL, NULL, NULL), " +
      "(6, 18446744073709551616.0, -9223372036854775808.5, -18446744073709551615000.0, -100, " +
      "-0.00001, 1.5), " +
      "(7, -9223372036854775809.0, 18446744073709551615.0000000001, 9223372036854775807000.0, NULL, " +
      "0, NULL)",
  );
  run(
    db,
    "INSERT INTO u VALUES (1, ROW(12345, ARRAY[12345, NULL]), 123456789012345678904.0), " +
      "(2, NULL, NULL)",
  );
  return db;
}

// compactLeafTableDB exercises every v52 leaf form (format.md "Leaf node"). Table t: a fixed-key tree
// whose two leading primary-key columns are elided, a long shared key prefix, a dictionary column
// (status), base-plus-offsets over a fixed-width numeric slot and a timestamp, packed integer arrays
// (with NULLs and empty arrays), a mostly-NULL text column, and an index over status. Table u:
// variable-length text keys with a shared prefix and a key directory, a column of one value (offset
// width 0), and all-NULL columns. Rows are inserted in key order, one statement each.
// goldenPageSizeOf is a plaintext golden's page size: GOLDEN_PAGE_SIZE but for multiway_split.jed,
// whose edited leaves must hold 32 values stored whole beside enough rows (spec/fileformat/verify.rb).
// decimal_wide_table.jed's 16-byte slots and 39-digit decimals make rows wider than a 256-byte page
// admits.
function goldenPageSizeOf(name: string): number {
  if (name === "multiway_split.jed") return 512;
  if (name === "decimal_wide_table.jed") return 1024;
  return GOLDEN_PAGE_SIZE;
}

// multiwaySplitDB is a tree shaped by single-row edits that take the multi-way leaf split
// (format.md "Multi-way split"), at page size 512. Table a: dense leaves whose v and x columns store
// no offsets, each edited leaf holding 16 distant v values before the edited row and 16 distant x
// values after it (each stored whole, region kind 6, which keeps up to 16); one replaced row and one
// inserted row take distant values in both columns, so a half holding either of them and either
// group holds 17, which no region stores whole, no two-way split fits, and each leaf splits in three.
// Table b: keys outside a shared prefix land at a leaf's edge and split two-way.
function multiwaySplitDB(): Engine {
  const db = new Engine(GOLDEN_ENV);
  db.pageSize = goldenPageSizeOf("multiway_split.jed");
  run(db, "CREATE TABLE a (id i32 PRIMARY KEY, v i64, x i64)");
  const far = "4000000000000";
  const distant = (i: number): [string, string] => {
    if (i >= 2 && i <= 17) return [far, "7"];
    if (i >= 90 && i <= 105) return ["7", far];
    if (i >= 115 && i <= 130) return [`-${far}`, "7"];
    if (i >= 175 && i <= 190) return ["7", `-${far}`];
    return ["7", "7"];
  };
  for (let i = 1; i <= 600; i++) {
    const [v, x] = distant(i);
    if (i !== 160) run(db, `INSERT INTO a VALUES (${i}, ${v}, ${x})`);
  }
  run(db, "UPDATE a SET v = 8000000000000, x = 8000000000000 WHERE id = 60");
  run(db, "INSERT INTO a VALUES (160, -8000000000000, -8000000000000)");
  run(db, "CREATE TABLE b (k text PRIMARY KEY, n i32)");
  for (let i = 0; i < 306; i++) {
    run(db, `INSERT INTO b VALUES ('customer/acct/${String(i).padStart(3, "0")}', 1)`);
  }
  run(db, "INSERT INTO b VALUES ('a', 2)");
  run(db, "INSERT INTO b VALUES ('z', 3)");
  run(db, "INSERT INTO b VALUES ('customer/b', 5)");
  run(db, "INSERT INTO b VALUES ('customer/a', 4)");
  return db;
}

function compactLeafTableDB(): Engine {
  const db = goldenDb();
  run(
    db,
    "CREATE TABLE t (tenant i32, id i64, status text, amount numeric(10,2), ts timestamp, " +
      "tags i32[], note text, PRIMARY KEY (tenant, id))",
  );
  run(db, "CREATE INDEX t_status_idx ON t (status)");
  const statuses = ["open", "closed", "void"];
  const two = (n: number): string => String(n).padStart(2, "0");
  for (let i = 0; i < 60; i++) {
    let tags = `ARRAY[${i % 5}, ${i % 7}]`;
    if (i % 10 === 0) tags = "NULL";
    else if (i % 10 === 1) tags = "'{}'";
    const note = i % 20 === 3 ? "'n'" : "NULL";
    run(
      db,
      `INSERT INTO t VALUES (7, ${1000 + i}, '${statuses[i % 3]}', ${100 + i}.${two(i)}, ` +
        `'2024-01-01 ${two(Math.floor(i / 60))}:${two(i % 60)}:00', ${tags}, ${note})`,
    );
  }
  run(db, "CREATE TABLE u (name text PRIMARY KEY, n i16, flag boolean, z i32)");
  for (let i = 0; i < 30; i++) {
    run(db, `INSERT INTO u VALUES ('user/alpha/${two(i)}', 5, NULL, NULL)`);
  }
  return db;
}

// byteaTableDB exercises the value codec's bytea branch (u16 length + raw bytes): a multi-
// byte value (a-f hex), the empty byte string, embedded 0x00 bytes, a high byte (0xFF), a
// NULL, and a lone 0x00. The PK stays i32 (no bytea key this slice). Literals are the `\x`
// hex input form, adapting to the bytea column (spec/design/types.md §6).
function byteaTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, b bytea)");
  run(db, "INSERT INTO t VALUES (1, '\\xdeadbeef')");
  run(db, "INSERT INTO t VALUES (2, '\\x')");
  run(db, "INSERT INTO t VALUES (3, '\\x000102')");
  run(db, "INSERT INTO t VALUES (4, '\\xff')");
  run(db, "INSERT INTO t VALUES (5, NULL)");
  run(db, "INSERT INTO t VALUES (6, '\\x00')");
  return db;
}

// overflowTableDB has large INCOMPRESSIBLE text + bytea values that spill OUT-OF-LINE PLAIN to
// overflow pages (spec/design/large-values.md §12): at page_size 256 a ~600/300-byte value
// exceeds RECORD_MAX (114); compression is attempted first (Slice B) but rejected by
// store-smaller, so the record holds a 0x02 pointer and the raw bytes live in a page_type-4
// chain. Row 1 spills both columns (multi-page chains), row 2 stays inline, row 3 is NULL/NULL.
// Must match the Ruby reference's OVERFLOW_TABLE (spec/fileformat/verify.rb).
function overflowTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, body text, blob bytea)");
  run(db, `INSERT INTO t VALUES (1, '${fillerText(600)}', '\\x${fillerBytesHex(300)}')`);
  run(db, "INSERT INTO t VALUES (2, 'small', '\\xcafe')");
  run(db, "INSERT INTO t VALUES (3, NULL, NULL)");
  return db;
}

// compressedTableDB has large COMPRESSIBLE values exercising Slice B's forms (large-values.md
// §13, format.md "Large values", lz4.md): row 1's "x"-run text and 0xAB-run bytea both become
// 0x03 inline-compressed; row 2's half-filler/half-run text compresses to ~200 B — smaller than
// plain but still over RECORD_MAX → 0x04 external-compressed (a chain carrying the COMPRESSED
// block); row 3 stays inline-plain; row 4 is NULL/NULL. Must match the Ruby reference's
// COMPRESSED_TABLE (spec/fileformat/verify.rb).
function compressedTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, body text, blob bytea)");
  run(db, `INSERT INTO t VALUES (1, '${"x".repeat(600)}', '\\x${"ab".repeat(200)}')`);
  run(db, `INSERT INTO t VALUES (2, '${fillerText(200)}${"y".repeat(200)}', NULL)`);
  run(db, "INSERT INTO t VALUES (3, 'tiny', '\\xcafe')");
  run(db, "INSERT INTO t VALUES (4, NULL, NULL)");
  return db;
}

// uuidTableDB has a uuid PRIMARY KEY (the first golden with a NON-integer stored key — the
// load-bearing §8 cross-core key-path proof) plus a nullable uuid column. Exercises the value
// codec's fixed-16-byte uuid branch (no length prefix), the uuid key encoding (bare 16 bytes),
// a present and a NULL uuid value, and the nil/max boundary UUIDs. Must match the Ruby
// reference's UUID_TABLE (spec/fileformat/verify.rb).
function uuidTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id uuid PRIMARY KEY, ref uuid)");
  run(
    db,
    "INSERT INTO t VALUES " +
      "('00000000-0000-0000-0000-000000000000', '550e8400-e29b-41d4-a716-446655440000'), " +
      "('550e8400-e29b-41d4-a716-446655440000', NULL), " +
      "('f47ac10b-58cc-4372-a567-0e02b2c3d479', '00000000-0000-0000-0000-000000000000'), " +
      "('ffffffff-ffff-ffff-ffff-ffffffffffff', 'ffffffff-ffff-ffff-ffff-ffffffffffff')",
  );
  return db;
}

// defaultTableDB exercises the DEFAULT column constraint on disk — the catalog flags bit2 + the
// pre-evaluated default value (written after the typmod). Covers an int default, a text default,
// a DEFAULT NULL, a NOT NULL column with a default, a decimal default coerced to numeric(6,2),
// and a plain no-default column. Row 1 takes every default; row 2 provides all values.
function defaultTableDB(): Engine {
  const db = goldenDb();
  run(
    db,
    "CREATE TABLE t (id i32 PRIMARY KEY, n i32 DEFAULT 0, note text DEFAULT 'none', " +
      "maybe i32 DEFAULT NULL, req i32 NOT NULL DEFAULT 7, amt numeric(6,2) DEFAULT 1.5, plain i16)",
  );
  run(db, "INSERT INTO t (id) VALUES (1)");
  run(db, "INSERT INTO t VALUES (2, 42, 'hi', 5, 9, 2.00, 100)");
  return db;
}

// defaultExprTableDB exercises EXPRESSION column defaults on disk (v8) — the catalog flags bit3
// (default_is_expr) + the expr-text written after the typmod: a `uuid DEFAULT uuidv7()`, an
// `i32 DEFAULT 1 + 1`, a CONSTANT default beside them (bit2), and a plain no-default column.
// EMPTY table — the catalog encoding is the cross-core proof; the per-row evaluation is covered
// by the conformance corpus.
function defaultExprTableDB(): Engine {
  const db = goldenDb();
  run(
    db,
    "CREATE TABLE t (id i32 PRIMARY KEY, g uuid DEFAULT uuidv7(), n i32 DEFAULT 1 + 1, " +
      "k i32 DEFAULT 7, plain i16)",
  );
  return db;
}

// containerDefaultTableDB rebuilds container_default_table.jed: expression defaults on array and range
// columns (v92, spec/design/constraints.md §2).
function containerDefaultTableDB(): Engine {
  const db = goldenDb();
  run(
    db,
    "CREATE TABLE t (id i32 PRIMARY KEY, tags text[] NOT NULL DEFAULT '{}', " +
      "xs i32[] DEFAULT ARRAY[1, 2], r i32range DEFAULT int4range(1, 5))",
  );
  run(db, "INSERT INTO t (id) VALUES (1)");
  run(db, "INSERT INTO t VALUES (2, '{a}', NULL, 'empty')");
  return db;
}

// varbytesLengthTableDB rebuilds varbytes_length_table.jed: varbytes bodies whose length prefix takes
// one, two and three bytes (v94) — array elements, a composite field and constant defaults, each with a
// value past 65535 bytes.
function varbytesLengthTableDB(): Engine {
  const db = goldenDb();
  const long = (s: string): string => s.repeat(70000);
  run(db, "CREATE TYPE c AS (n i32, s text)");
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, tags text[], c c)");
  run(
    db,
    `INSERT INTO t VALUES (1, ARRAY['', '${"a".repeat(127)}', NULL, '${"b".repeat(128)}', ` +
      `'${long("x")}'], ROW(1, '${long("y")}')), (2, ARRAY['z'], ROW(2, 'short'))`,
  );
  run(
    db,
    `CREATE TABLE u (id i32 PRIMARY KEY, bins bytea[], d text DEFAULT '${long("d")}', ` +
      `j json DEFAULT '"${long("j")}"')`,
  );
  run(
    db,
    "INSERT INTO u (id, bins) VALUES " +
      `(1, ARRAY['\\x00'::bytea, '\\x${"01".repeat(300)}'::bytea, '\\x${long("02")}'::bytea])`,
  );
  return db;
}

// generatedTableDB exercises stored generated columns (format v55,
// spec/design/generated-columns.md §6): column flags bit7 is_generated with bit3, the generation
// text in the expr-text slot — scalar, NOT NULL text, array and range entries. EMPTY table — the
// catalog encoding is the cross-core proof.
function generatedTableDB(): Engine {
  const db = goldenDb();
  run(
    db,
    "CREATE TABLE t (id i32 PRIMARY KEY, a i32, " +
      "g i32 GENERATED ALWAYS AS (a * 2) STORED, " +
      "s text NOT NULL GENERATED ALWAYS AS (a::text || 'x') STORED, " +
      "arr i32[] GENERATED ALWAYS AS (ARRAY[a, id]) STORED, " +
      "r i32range GENERATED ALWAYS AS (i32range(a, a + 1)) STORED)",
  );
  return db;
}

// generatedVirtualTableDB exercises virtual generated columns (format v62,
// spec/design/generated-columns.md §9): column flags bit0 generated_virtual with bit7 and bit3 on
// scalar, NOT NULL decimal(6,1), array and range entries, beside a stored one. Every row stores NULL
// in every virtual slot.
function generatedVirtualTableDB(): Engine {
  const db = goldenDb();
  run(
    db,
    "CREATE TABLE t (id i32 PRIMARY KEY, a i32, " +
      "v i32 GENERATED ALWAYS AS (a * 2), " +
      "d decimal(6,1) NOT NULL GENERATED ALWAYS AS (coalesce(a, 0) / 3.0) VIRTUAL, " +
      "arr i32[] GENERATED ALWAYS AS (ARRAY[a, id]) VIRTUAL, " +
      "r i32range GENERATED ALWAYS AS (i32range(a, a + 1)), " +
      "s i32 GENERATED ALWAYS AS (a + 1) STORED)",
  );
  run(db, "INSERT INTO t (id, a) VALUES (1, 10), (2, NULL)");
  return db;
}

// timestampTableDB exercises the value codec's i64-instant branch (type code 8): a positive
// instant, a pre-1970 negative one, a BC-era one, the ±infinity sentinels, and a NULL. The
// literals parse to the same micros the golden stores. The PK stays i32.
function timestampTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, ts timestamp)");
  run(db, "INSERT INTO t VALUES (1, '2024-01-01 12:00:00')");
  run(db, "INSERT INTO t VALUES (2, '1969-12-31 23:59:59.5')");
  run(db, "INSERT INTO t VALUES (3, '0001-01-01 00:00:00 BC')");
  run(db, "INSERT INTO t VALUES (4, '-infinity')");
  run(db, "INSERT INTO t VALUES (5, 'infinity')");
  run(db, "INSERT INTO t VALUES (6, NULL)");
  return db;
}

// timestamptzTableDB exercises the same 8-byte branch under type code 9; the +05 literal
// normalizes to UTC before storage.
function timestamptzTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, ts timestamptz)");
  run(db, "INSERT INTO t VALUES (1, '2024-01-01 12:00:00+00')");
  run(db, "INSERT INTO t VALUES (2, '2024-01-01 12:00:00+05')");
  run(db, "INSERT INTO t VALUES (3, '1969-12-31 23:59:59.5+00')");
  run(db, "INSERT INTO t VALUES (4, '-infinity')");
  run(db, "INSERT INTO t VALUES (5, 'infinity')");
  run(db, "INSERT INTO t VALUES (6, NULL)");
  return db;
}

// intervalTableDB exercises the value codec's fixed 16-byte interval branch (type code 11): a
// positive multi-field value, a negative value, the zero interval, a months-only '1 mon' vs a
// span-equal-but-byte-distinct '30 days', and a NULL. The bare-string literals adapt.
function intervalTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, d interval)");
  run(db, "INSERT INTO t VALUES (1, '1 mon 2 days 03:04:05')");
  run(db, "INSERT INTO t VALUES (2, '-1 day')");
  run(db, "INSERT INTO t VALUES (3, '0 seconds')");
  run(db, "INSERT INTO t VALUES (4, '1 mon')");
  run(db, "INSERT INTO t VALUES (5, '30 days')");
  run(db, "INSERT INTO t VALUES (6, NULL)");
  return db;
}

// intervalPkTableDB is a golden with a fixed-width SIGNED 16-byte stored key — the
// interval-span-i128 encoding (encoding.md §2.10). Rows store in canonical-span (= key) order:
// -1 mon < -1 day < 0 < 1 sec < 1 day < 1 mon < 100 years; all spans distinct (span-equal intervals
// collide on the span key). Inserted in ascending key order to match verify.rb's build_tree (the
// split shape is order-sensitive); the out-of-order proof is in the conformance test.
function intervalPkTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (k interval PRIMARY KEY, v i32)");
  run(db, "INSERT INTO t VALUES ('-1 mon', 6)");
  run(db, "INSERT INTO t VALUES ('-1 day', 5)");
  run(db, "INSERT INTO t VALUES ('0 seconds', 4)");
  run(db, "INSERT INTO t VALUES ('1 sec', 1)");
  run(db, "INSERT INTO t VALUES ('1 day', 2)");
  run(db, "INSERT INTO t VALUES ('1 mon', 3)");
  run(db, "INSERT INTO t VALUES ('100 years', 7)");
  return db;
}

// float64TableDB exercises the value codec's 8-byte IEEE branch (type code 12): a positive
// fraction, a negative value, +0 and -0 (the sign bit is preserved on disk — distinct bytes), both
// infinities, a canonicalized NaN (stored as the single quiet pattern 0x7FF8…000), a NULL, and
// Float64 max (a full mantissa). Finite values enter via bare numeric literals (decimal adaptation);
// the specials enter via typed literals in INSERT ... SELECT (a VALUES slot takes only bare literals
// this slice — float.md). PK is i32 here so this exercises the float VALUE codec in a non-key column
// (the float PRIMARY KEY form is float64PkTableDB).
function float64TableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, d f64)");
  run(db, "INSERT INTO t VALUES (1, 1.5)");
  run(db, "INSERT INTO t VALUES (2, -2.5)");
  run(db, "INSERT INTO t VALUES (3, 0.0)");
  run(db, "INSERT INTO t SELECT 4, f64 '-0'");
  run(db, "INSERT INTO t SELECT 5, f64 'Infinity'");
  run(db, "INSERT INTO t SELECT 6, f64 '-Infinity'");
  run(db, "INSERT INTO t SELECT 7, f64 'NaN'");
  run(db, "INSERT INTO t VALUES (8, NULL)");
  run(db, "INSERT INTO t SELECT 9, f64 '1.7976931348623157e308'");
  return db;
}

// float32TableDB exercises the value codec's 4-byte IEEE branch (type code 13): the same
// special-value coverage as float64TableDB (canonicalized NaN → 0x7FC00000) plus 100.25 (exactly
// representable in binary32). PK is i32 (the float PRIMARY KEY form is float32PkTableDB).
function float32TableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, r f32)");
  run(db, "INSERT INTO t VALUES (1, 1.5)");
  run(db, "INSERT INTO t VALUES (2, -2.5)");
  run(db, "INSERT INTO t VALUES (3, 0.0)");
  run(db, "INSERT INTO t SELECT 4, f32 '-0'");
  run(db, "INSERT INTO t SELECT 5, f32 'Infinity'");
  run(db, "INSERT INTO t SELECT 6, f32 '-Infinity'");
  run(db, "INSERT INTO t SELECT 7, f32 'NaN'");
  run(db, "INSERT INTO t VALUES (8, NULL)");
  run(db, "INSERT INTO t VALUES (9, 100.25)");
  return db;
}

// float64PkTableDB exercises a f64 PRIMARY KEY (the float-order-preserving key, encoding.md §2.8):
// the B-tree iterates float keys in the float total order (-Inf < finite < +Inf < NaN; -0 = +0).
// In-contract literal values only, so the image is cross-core byte-identical; the row set matches
// FLOAT64_PK_TABLE in spec/fileformat/verify.rb (insertion order is irrelevant — the PK store sorts).
function float64PkTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE fk (k f64 PRIMARY KEY, v i32)");
  run(db, "INSERT INTO fk VALUES (1.5, 1)");
  run(db, "INSERT INTO fk SELECT f64 '-Infinity', 2");
  run(db, "INSERT INTO fk VALUES (0.0, 3)");
  run(db, "INSERT INTO fk SELECT f64 'NaN', 4");
  run(db, "INSERT INTO fk VALUES (-1.5, 5)");
  run(db, "INSERT INTO fk SELECT f64 'Infinity', 6");
  return db;
}

// float32PkTableDB is float64PkTableDB at binary32 width (the 4-byte float-order-preserving key §2.8).
function float32PkTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE fk (k f32 PRIMARY KEY, v i32)");
  run(db, "INSERT INTO fk VALUES (1.5, 1)");
  run(db, "INSERT INTO fk SELECT f32 '-Infinity', 2");
  run(db, "INSERT INTO fk VALUES (0.0, 3)");
  run(db, "INSERT INTO fk SELECT f32 'NaN', 4");
  run(db, "INSERT INTO fk VALUES (-1.5, 5)");
  run(db, "INSERT INTO fk SELECT f32 'Infinity', 6");
  return db;
}

// dateTableDB exercises the value codec's date branch (type code 16): the 4-byte i32 day-count
// body (same int-be-signflip codec as i32). A positive date, a pre-1970 negative one, a BC-era
// one, the −infinity/+infinity sentinels (i32 min/max), and a NULL. The bare-string literals adapt
// to the date column. PK is i32 (spec/design/date.md).
function dateTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, d date)");
  run(db, "INSERT INTO t VALUES (1, '2024-01-15')");
  run(db, "INSERT INTO t VALUES (2, '1969-12-31')");
  run(db, "INSERT INTO t VALUES (3, '0044-03-15 BC')");
  run(db, "INSERT INTO t VALUES (4, '-infinity')");
  run(db, "INSERT INTO t VALUES (5, 'infinity')");
  run(db, "INSERT INTO t VALUES (6, NULL)");
  return db;
}

// compositeTypeTableDB: a composite TYPE defined + persisted (v9), used by a stored composite COLUMN
// (S3 — the recursive value codec). Exercises the kind-tagged catalog (a composite-type entry, kind
// 1, before the table entry, kind 0), a composite column (type_code 14), and the value codec's null
// bitmap + present-field bodies (row 2's NULL zip field).
function compositeTypeTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TYPE addr AS (street text NOT NULL, zip i32)");
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, home addr DEFAULT ROW('Elm', 1))");
  run(db, "INSERT INTO t VALUES (1, ROW('Main', 90210))");
  run(db, "INSERT INTO t VALUES (2, ROW('Oak', NULL))");
  return db;
}

// temporalTypmodTableDB: timestamp precision and interval qualifier typmods (v43 —
// spec/design/timestamp.md §8, interval.md §6.1): the temporal typmod slot on columns and composite
// fields; stored values are rounded/cut on INSERT. Must match spec/fileformat/verify.rb's
// TEMPORAL_TYPMOD_TABLE.
function temporalTypmodTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TYPE stamp AS (at timestamp(1), d interval minute)");
  run(
    db,
    "CREATE TABLE t (id i32 PRIMARY KEY, ts timestamp(3), tz timestamptz(0), " +
      "iv interval day to second(2))",
  );
  run(db, "CREATE TABLE u (id i32 PRIMARY KEY, iy interval year, ip interval(4))");
  run(db, "CREATE TABLE v (id i32 PRIMARY KEY, s stamp)");
  run(
    db,
    "INSERT INTO t VALUES (1, '2024-01-01 12:00:00.1234', '2024-01-01 12:00:00.4+00', " +
      "'1 day 02:03:04.567'), (2, NULL, NULL, NULL)",
  );
  run(db, "INSERT INTO u VALUES (1, '2 years 5 months', '1.23449'), (2, NULL, NULL)");
  run(
    db,
    "INSERT INTO v VALUES (1, ROW('2024-01-01 12:00:00.05', '3 minutes 20 seconds')), (2, NULL)",
  );
  return db;
}

// compositeKeyTableDB: a composite-TYPED column used as the PRIMARY KEY (the third container key,
// composite-field-slots, encoding.md §2.15 / composite.md §6) — distinct from compositePkTableDB (a
// flat tuple of scalars). The stored key is the per-field §2.2 nullable slots. Rows are INSERTed in
// ascending composite-key order (lexicographic — street, then zip breaking the 'Main' tie); the tree
// shape is insertion-order sensitive.
function compositeKeyTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TYPE addr AS (street text NOT NULL, zip i32 NOT NULL)");
  run(db, "CREATE TABLE t (id i32, home addr, PRIMARY KEY (home))");
  run(db, "INSERT INTO t VALUES (1, ROW('', -1))");
  run(db, "INSERT INTO t VALUES (2, ROW('Elm', 100))");
  run(db, "INSERT INTO t VALUES (3, ROW('Main', 5))");
  run(db, "INSERT INTO t VALUES (4, ROW('Main', 90210))");
  return db;
}

// domainTableDB: domains (format v58, spec/design/domain.md §7) — a domain PRIMARY KEY over a
// domain, a domain column with an expression DEFAULT, a varchar(5) domain with a "C" collation, an
// array of a domain, a domain over an array of a domain, and a composite with domain-typed fields.
function domainTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE DOMAIN posint AS i32 CHECK (VALUE > 0)");
  run(db, "CREATE DOMAIN small AS posint NOT NULL DEFAULT 1 CONSTRAINT lt100 CHECK (VALUE < 100)");
  run(db, "ALTER DOMAIN small ADD CONSTRAINT nv CHECK (VALUE <> 50) NOT VALID");
  run(db, 'CREATE DOMAIN code AS varchar(5) COLLATE "C"');
  run(db, "CREATE DOMAIN posints AS posint[] CHECK (cardinality(VALUE) < 4)");
  run(db, "CREATE TYPE pt AS (x posint, ys posint[])");
  run(
    db,
    "CREATE TABLE t (id small PRIMARY KEY, n posint DEFAULT 5, c code, ps posint[], arr posints, p pt)",
  );
  run(db, "INSERT INTO t VALUES (1, 2, 'ab', '{1,2}', '{3}', ROW(4, '{5}'))");
  run(db, "INSERT INTO t VALUES (2, NULL, NULL, NULL, NULL, NULL)");
  return db;
}

// functionTableDB exercises function definitions (format v76, catalog group 11, spec/fileformat/
// format.md *Function entry*; builtin-registration.md D12): an unnamed-parameter definition over
// int64_add, one with named parameters, a domain-typed parameter and a constant DEFAULT over
// int32_add, and one with an expression DEFAULT over text_upper; the table uses the domain.
function functionTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE DOMAIN posint AS i32 CHECK (VALUE > 0)");
  run(db, "CREATE FUNCTION my_add(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_add'");
  run(
    db,
    "CREATE FUNCTION dbl(a posint, b i32 DEFAULT 1) RETURNS i32 LANGUAGE internal AS 'int32_add'",
  );
  run(
    db,
    "CREATE FUNCTION shout(s text DEFAULT 'x' || 'y') RETURNS text LANGUAGE internal AS 'text_upper' IMMUTABLE",
  );
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, n posint)");
  run(db, "INSERT INTO t VALUES (1, 2)");
  run(db, "INSERT INTO t VALUES (2, NULL)");
  return db;
}

// operatorTableDB exercises operator, aggregate and cast definitions (format v77, catalog groups
// 12–14, spec/fileformat/format.md *Operator entry*, *Aggregate entry*, *Cast entry*): a binary
// operator with a commutator, a prefix operator, an aggregate without and one with a final function
// and an initial condition, and an assignment cast over a host function.
function operatorTableDB(): Engine {
  const db = goldenDb(OPERATOR_ENV);
  run(db, "CREATE FUNCTION add8(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_add'");
  run(db, "CREATE FUNCTION neg8(i64) RETURNS i64 LANGUAGE internal AS 'int64_neg'");
  run(db, "CREATE FUNCTION sub8(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_sub'");
  run(db, "CREATE OPERATOR ### (FUNCTION = add8, LEFTARG = i64, RIGHTARG = i64, COMMUTATOR = ###)");
  run(db, "CREATE OPERATOR !! (FUNCTION = neg8, RIGHTARG = i64)");
  run(db, "CREATE AGGREGATE s1(i64) (SFUNC = add8, STYPE = i64)");
  run(
    db,
    "CREATE AGGREGATE s2(i64) (SFUNC = add8, STYPE = i64, FINALFUNC = neg8, INITCOND = '10')",
  );
  run(db, "CREATE AGGREGATE s0(*) (SFUNC = neg8, STYPE = i64, INITCOND = '1')");
  run(
    db,
    "CREATE AGGREGATE s3(i64) (SFUNC = add8, STYPE = i64, COMBINEFUNC = add8, MSFUNC = add8, MINVFUNC = sub8, MSTYPE = i64, MFINALFUNC = neg8, MINITCOND = '0')",
  );
  run(
    db,
    "CREATE AGGREGATE s4(i64 ORDER BY i64) (SFUNC = add8, STYPE = i64, FINALFUNC = add8, INITCOND = '0', HYPOTHETICAL)",
  );
  run(db, "CREATE AGGREGATE s5(cents) (KERNEL = 'int64_sum')");
  run(db, "CREATE CAST (cents AS i64) WITH FUNCTION cent_val(cents) AS ASSIGNMENT");
  run(
    db,
    "CREATE TABLE t (id i32 PRIMARY KEY, n i64, CONSTRAINT sum_ok CHECK (add8(n, n) = (n ### n)))",
  );
  run(db, "INSERT INTO t VALUES (1, 2)");
  return db;
}

// countedKernel streams n rows of row(i) for i in 1 … n, n its first argument.
function countedKernel(row: (i: bigint) => Value[]): HostSetKernel {
  return (_ctx, a) => countedRows(a[0]!.kind === "int" ? a[0]!.int : 0n, row);
}

function countedRows(n: bigint, row: (i: bigint) => Value[]): HostRows {
  let i = 0n;
  return {
    next: () => {
      if (i >= n) return null;
      i++;
      return row(i);
    },
  };
}

// SET_GOLDEN_ENV is GOLDEN_ENV's bundles plus the set-returning kernels set_function_table.jed's
// definitions bind: jed.test/k.series(i64, i64) SETOF i64 (its first argument … its second),
// jed.test/k.pairs(i64) TABLE(n i64, label text) and jed.test/k.recs(i64) SETOF record (the integer
// row number in every column).
const SET_GOLDEN_ENV = GOLDEN_ENV.toBuilder()
  .registerKernel({
    name: "jed.test/k.series",
    args: [kernelType("i64"), kernelType("i64")],
    result: kernelType("i64"),
    setKernel: (_ctx, a) => {
      const lo = a[0]!.kind === "int" ? a[0]!.int : 0n;
      const hi = a[1]!.kind === "int" ? a[1]!.int : 0n;
      return countedRows(hi - lo + 1n, (i) => [intValue(lo + i - 1n)]);
    },
    volatility: "immutable",
  })
  .registerKernel({
    name: "jed.test/k.pairs",
    args: [kernelType("i64")],
    result: kernelComposite({ name: "n", type: "i64" }, { name: "label", type: "text" }),
    setKernel: countedKernel((i) => [intValue(i), textValue("#")]),
    volatility: "immutable",
  })
  .registerKernel({
    name: "jed.test/k.recs",
    args: [kernelType("i64")],
    result: kernelType("record"),
    setKernel: (ctx, a) => {
      const width = ctx.resultType().numFields();
      return countedKernel((i) => Array.from({ length: width }, () => intValue(i)))(ctx, a);
    },
    volatility: "immutable",
  })
  .build();

// setFunctionTableDB exercises set-returning function definitions (format v79, a function entry's
// returns byte, spec/fileformat/format.md *Function entry*): RETURNS SETOF i64, RETURNS TABLE of two
// columns and RETURNS SETOF record.
function setFunctionTableDB(): Engine {
  const db = goldenDb(SET_GOLDEN_ENV);
  run(
    db,
    "CREATE FUNCTION nums(a i64, b i64) RETURNS SETOF i64 LANGUAGE internal AS 'jed.test/k.series'",
  );
  run(
    db,
    "CREATE FUNCTION labelled(i64) RETURNS TABLE(n i64, label text) LANGUAGE internal AS 'jed.test/k.pairs'",
  );
  run(db, "CREATE FUNCTION recs(i64) RETURNS SETOF record LANGUAGE internal AS 'jed.test/k.recs'");
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, n i64)");
  run(db, "INSERT INTO t VALUES (1, 2)");
  return db;
}

// WINDOW_GOLDEN_ENV is GOLDEN_ENV's bundles plus the window kernels window_function_table.jed's
// definitions bind: jed.test/k.rn() → i64 (the position + 1) and jed.test/k.lag(anyelement, i64) →
// anyelement (the value the second argument's rows before).
const WINDOW_GOLDEN_ENV = GOLDEN_ENV.toBuilder()
  .registerKernel({
    name: "jed.test/k.rn",
    args: [],
    result: kernelType("i64"),
    windowKernel: (_ctx, w) => intValue(BigInt(w.currentPosition() + 1)),
    volatility: "immutable",
  })
  .registerKernel({
    name: "jed.test/k.lag",
    args: [kernelType("anyelement"), kernelType("i64")],
    result: kernelType("anyelement"),
    windowKernel: (_ctx, w) => {
      const off = w.argCurrent(1);
      const n = off.kind === "int" ? off.int : 0n;
      return w.argInPartition(0, -Number(n), "current") ?? nullValue();
    },
    volatility: "immutable",
  })
  .build();

// windowFunctionTableDB exercises window function definitions (format v80, a function entry's
// returns byte 3, spec/fileformat/format.md *Function entry*).
function windowFunctionTableDB(): Engine {
  const db = goldenDb(WINDOW_GOLDEN_ENV);
  run(db, "CREATE FUNCTION rn() RETURNS i64 WINDOW LANGUAGE internal AS 'jed.test/k.rn'");
  run(
    db,
    "CREATE FUNCTION prev(v anyelement, n i64 DEFAULT 1) RETURNS anyelement WINDOW LANGUAGE internal AS 'jed.test/k.lag'",
  );
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, n i64)");
  run(db, "INSERT INTO t VALUES (1, 2)");
  return db;
}

// bpcharTableDB: v60 bpchar (spec/design/bpchar.md §8): a char(4) PRIMARY KEY (the key strips the
// padding, the row keeps it), a char(3) column, an unbounded bpchar, a char(2)[] and a composite with
// a char(3) field. Must match spec/fileformat/verify.rb's BPCHAR_TABLE.
function bpcharTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TYPE pc AS (f char(3), g bpchar)");
  run(
    db,
    "CREATE TABLE t (code char(4) PRIMARY KEY, c character(3), b bpchar, tags char(2)[], p pc)",
  );
  run(
    db,
    "INSERT INTO t VALUES ('zz', 'abc', NULL, '{}', ROW(NULL, NULL)), " +
      "('a', 'x', 'free  ', '{a,bc}', ROW('ab', 'y ')), ('b c', NULL, 'y', NULL, NULL)",
  );
  return db;
}

// timeTableDB: v66 time (spec/design/time.md §5): a time PRIMARY KEY, a time(3) column, a time(2)[]
// column, and a composite with time(0) / time fields. Must match spec/fileformat/verify.rb's
// TIME_TABLE.
function timeTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TYPE span AS (starts time(0), ends time)");
  run(db, "CREATE TABLE t (k time PRIMARY KEY, a time(3), tags time(2)[])");
  run(db, "CREATE TABLE v (id i32 PRIMARY KEY, s span)");
  run(
    db,
    "INSERT INTO t VALUES ('00:00', '12:34:56.1234', '{10:00:00.123,NULL}'), " +
      "('01:02:03.5', NULL, NULL), ('24:00', '23:59:59.9996', '{}')",
  );
  run(db, "INSERT INTO v VALUES (1, ROW('09:00:00.5', '10:30')), (2, NULL)");
  return db;
}

// arrayTypmodTableDB: array element typmods (format v59, spec/design/array.md §13): every element
// descriptor carries its scalar's typmod slot — on array columns, a composite's array field, and a
// domain's array base; a `dn[]` column takes its domain's typmod. Values are coerced on INSERT.
function arrayTypmodTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TYPE c AS (xs decimal(4,1)[])");
  run(db, "CREATE DOMAIN dn AS decimal(3,1)");
  run(db, "CREATE DOMAIN da AS varchar(2)[]");
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, n decimal(5,2)[], v varchar(3)[])");
  run(db, "CREATE TABLE z (id i32 PRIMARY KEY, p decimal[], s text[])");
  run(
    db,
    "CREATE TABLE u (id i32 PRIMARY KEY, ts timestamp(2)[], tz timestamptz(0)[], " +
      "iv interval day to second(1)[])",
  );
  run(db, "CREATE TABLE w (id i32 PRIMARY KEY, x c, a dn[], b da)");
  run(db, "INSERT INTO t VALUES (1, '{{1.25,NULL},{3,4.5}}', '{ab,\"xyz  \"}'), (2, NULL, NULL)");
  run(db, "INSERT INTO z VALUES (1, '{1.5}', '{a}'), (2, NULL, NULL)");
  run(
    db,
    "INSERT INTO u VALUES (1, '{\"2024-01-01 12:00:00.125\"}', " +
      "'{\"2024-01-01 12:00:00.5+00\"}', '{\"1 day 02:03:04.56\"}'), (2, NULL, NULL, NULL)",
  );
  run(
    db,
    "INSERT INTO w VALUES (1, ROW('{1.25,NULL}'), '{1.25}', '{\"ab  \",cd}'), " +
      "(2, NULL, NULL, NULL)",
  );
  return db;
}

// enumTableDB: enum types (format v57, spec/design/enum.md) — an enum PRIMARY KEY, an enum[] column,
// a composite with an enum field, and an enum column with an expression DEFAULT. `meh` is added
// BEFORE 'ok', so its sort key is the two-byte midpoint `80 80`. Rows are INSERTed in key order.
function enumTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')");
  run(db, "ALTER TYPE mood ADD VALUE 'meh' BEFORE 'ok'");
  run(db, "CREATE TYPE mood_note AS (m mood, n i32)");
  run(db, "CREATE TABLE t (m mood PRIMARY KEY, ms mood[], note mood_note, d mood DEFAULT 'ok')");
  run(db, "INSERT INTO t VALUES ('sad', '{ok,meh}', ROW('happy', 1), 'ok')");
  run(db, "INSERT INTO t VALUES ('meh', NULL, ROW(NULL, 2), NULL)");
  run(db, "INSERT INTO t VALUES ('ok', '{}', NULL, 'sad')");
  run(db, "INSERT INTO t VALUES ('happy', '{happy,NULL,sad}', ROW('ok', NULL), 'happy')");
  return db;
}

// arrayCompositeTableDB: a composite type used as an array ELEMENT type (array-of-composite, array.md
// §12 AC1). The catalog array-column entry carries a composite element descriptor (element_type_code
// 14 + "addr") and the value body recurses (an array body whose elements are composite bodies). Row
// 2's element has a NULL `zip` field (the composite null-bitmap inside an element); row 3 mixes a
// present composite element with a NULL element (the array HAS_NULLS bitmap).
function arrayCompositeTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TYPE addr AS (street text NOT NULL, zip i32)");
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, items addr[])");
  run(db, `INSERT INTO t VALUES (1, '{"(Main,90210)","(Side,5)"}')`);
  run(db, `INSERT INTO t VALUES (2, '{"(Oak,)"}')`);
  run(db, `INSERT INTO t VALUES (3, '{"(A,1)",NULL}')`);
  run(db, "INSERT INTO t VALUES (4, '{}')");
  run(db, "INSERT INTO t VALUES (5, NULL)");
  return db;
}

// compositeArrayFieldTableDB: a composite type with an array-typed FIELD (array.md §12 — the mirror
// of array-of-composite). The catalog composite-type entry carries a code-15 array field
// (element_type_code 2 = i32) and the value body recurses (a composite body whose `pts` field is an
// array body). Row 2 has an empty array field {} (ndim 0); row 3 a NULL array field (the composite
// null-bitmap).
function compositeArrayFieldTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TYPE poly AS (name text, pts i32[])");
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, p poly)");
  run(db, "INSERT INTO t VALUES (1, ROW('a', '{10,20,30}'))");
  run(db, "INSERT INTO t VALUES (2, ROW('b', '{}'))");
  run(db, "INSERT INTO t VALUES (3, ROW('c', NULL))");
  return db;
}

// compositeRangeFieldTableDB: a composite type with RANGE-typed fields (v41 — composite.md §3): the
// catalog composite-type entry carries code-17 range fields (element_type_code 2 = i32, 6 = decimal)
// and the value body recurses. Row 2 has the empty range and a NULL numrange field; row 3 a NULL
// i32range field and an unbounded-lower numrange.
function compositeRangeFieldTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TYPE booking AS (room text, span i32range, amt numrange)");
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, b booking)");
  run(db, "INSERT INTO t VALUES (1, ROW('a', '[1,5)', '[1.5,2.25]'))");
  run(db, "INSERT INTO t VALUES (2, ROW('b', 'empty', NULL))");
  run(db, "INSERT INTO t VALUES (3, ROW('c', NULL, '(,10)'))");
  return db;
}

// nestedCompositeTableDB: nested composite types (a field whose type is another composite, by name)
// used by a column with a stored nested value (S3). `point` is created first (a referenced type must
// exist), but the on-disk order is name-sorted (`line`, `point`) — `line` sorts BEFORE the `point` it
// references, so the two-pass load is exercised; the row pins the recursive value codec descending
// through a composite field.
function nestedCompositeTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TYPE point AS (x i32 NOT NULL, y i32 NOT NULL)");
  run(db, "CREATE TYPE line AS (a point, b point)");
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, ln line)");
  run(db, "INSERT INTO t VALUES (1, ROW(ROW(1, 2), ROW(3, 4)))");
  return db;
}

// sequenceTableDB: two sequences (v12) — `s1` ascending, advanced 3 times (is_called, last_value 3),
// `s2` descending/fresh with a non-default cache + cycle — plus a one-row table, pinning the sequence
// catalog entry (entry_kind 2) and the catalog emission order (sequences before tables).
function sequenceTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE SEQUENCE s1");
  run(db, "SELECT nextval('s1')");
  run(db, "SELECT nextval('s1')");
  run(db, "SELECT nextval('s1')");
  run(db, "CREATE SEQUENCE s2 INCREMENT BY -2 MINVALUE -100 MAXVALUE -1 CACHE 5 CYCLE");
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)");
  run(db, "INSERT INTO t VALUES (1, 10)");
  return db;
}

// serialTableDB (v13): the OWNED-sequence link (the has_owner flag bit + the owner table-name/
// column-ordinal tail). The serial column id desugars to an i32 column that is NOT NULL (via the PK)
// with an expression DEFAULT nextval('t_id_seq'), and an OWNED sequence t_id_seq created alongside;
// one INSERT advances it once. Must match the Ruby reference's SERIAL_TABLE (spec/design/sequences.md §12).
function serialTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id serial PRIMARY KEY, v text)");
  run(db, "INSERT INTO t (v) VALUES ('hello')");
  return db;
}

// identityTableDB (v15): the two IDENTITY column flag bits (bit4 is_identity, bit5 identity_always)
// for both kinds, atop the same serial-shaped owned-sequence bytes. id is GENERATED ALWAYS (flags
// bit1+bit3+bit4+bit5), n is GENERATED BY DEFAULT (flags bit1+bit3+bit4); each gets an owned
// default-i64 sequence + an expression DEFAULT nextval('<seq>'). One INSERT advances both. Must
// match the Ruby reference's IDENTITY_TABLE (spec/fileformat/verify.rb), spec/design/sequences.md §13.
function identityTableDB(): Engine {
  const db = goldenDb();
  run(
    db,
    "CREATE TABLE t (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, " +
      "n int GENERATED BY DEFAULT AS IDENTITY, v text)",
  );
  run(db, "INSERT INTO t (v) VALUES ('hi')");
  return db;
}

// viewTableDB (v38, check options v39): three entry_kind = 5 view entries after the table entry, in
// name order (n, v, w) — the frozen `*` expansion with a CASCADED check option, a column-list rename
// with a view dependency and a LOCAL check option, and a table dependency with zero columns and no
// check option. Must match the Ruby reference's VIEW_TABLE (spec/fileformat/verify.rb),
// spec/design/views.md §3.
function viewTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (a i32 PRIMARY KEY, b text)");
  run(db, "INSERT INTO t VALUES (1, 'x'), (2, 'y')");
  run(db, "CREATE VIEW v AS SELECT * FROM t WHERE a > 0 WITH CHECK OPTION");
  run(db, "CREATE VIEW w (x) AS SELECT a FROM v WITH LOCAL CHECK OPTION");
  run(db, "CREATE VIEW n AS SELECT count(*) AS c FROM t");
  return db;
}

// matviewTableDB is the matview_table.jed golden (format_version 63,
// spec/design/materialized-views.md §5): a populated materialized view with a unique index, an
// unpopulated one, and a view over the first (a dep_kind 1 dependency). Must match the Ruby
// reference's MATVIEW_TABLE.
function matviewTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (a i32 PRIMARY KEY, b text)");
  run(db, "INSERT INTO t VALUES (1, 'x'), (2, 'y'), (3, NULL)");
  run(db, "CREATE MATERIALIZED VIEW mv AS SELECT a, b FROM t WHERE a > 1");
  run(db, "CREATE UNIQUE INDEX mv_a ON mv (a)");
  run(db, "CREATE MATERIALIZED VIEW mz AS SELECT * FROM t WITH NO DATA");
  run(db, "CREATE VIEW w AS SELECT a FROM mv");
  return db;
}

// viewOptionsTableDB is the view_options_table.jed golden (format_version 48, spec/design/views.md
// §6/§16): column defaults, the view flags byte, sequence and type dependencies, and a view entry
// spanning catalog pages.
function viewOptionsTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TYPE addr AS (street text, zip i32)");
  run(db, "CREATE SEQUENCE s");
  run(db, "CREATE TABLE t (a i32 PRIMARY KEY, b text)");
  run(
    db,
    "CREATE VIEW d WITH (security_barrier, security_invoker) AS SELECT a, b, nextval('s') AS n, NULL::addr AS x FROM t",
  );
  run(db, "ALTER VIEW d ALTER b SET DEFAULT 'z', ALTER a SET DEFAULT 1 + 1");
  const cols = Array.from({ length: 30 }, (_, i) => `${i + 1} AS c${i + 1}`).join(", ");
  run(db, `CREATE VIEW long_v AS SELECT ${cols}`);
  return db;
}

// collationTableDB is a reference-only COLLATION (v18 — entry_kind 3 metadata entry + per-column
// collations): the loaded unicode collation (the real version-pinned CLDR-DUCET root, UCA/UCD
// 17.0.0) as the per-database default (is_default), a column with explicit COLLATE "unicode" (flags
// bit6 + name), an un-annotated column inheriting the default (bit6 + name), and an explicit
// COLLATE "C" column (no collation). unicode is NOT imported — it is provided by a loaded bundle, and
// its metadata entry is emitted because the schema references it. Must match the Ruby COLLATION_TABLE.
function collationTableDB(): Engine {
  const db = goldenDb();
  db.setDefaultCollation("unicode"); // loaded — no import
  run(
    db,
    `CREATE TABLE t (id i32 PRIMARY KEY, name text COLLATE "unicode", ` +
      `plain text, byteorder text COLLATE "C")`,
  );
  run(db, `INSERT INTO t VALUES (1, 'a', 'b', 'z')`);
  run(db, `INSERT INTO t VALUES (2, 'z', 'a', 'a')`);
  return db;
}

// collationPKTableDB: a collated text PRIMARY KEY + a collated secondary index (slice 1e,
// encoding.md §2.12) — both keys store the unicode UCA sort key, so the B-tree iterates in
// collation order. unicode is loaded (not the default; its entry is emitted because the columns
// reference it). Must match the Ruby reference's COLLATION_PK_TABLE.
function collationPKTableDB(): Engine {
  const db = goldenDb();
  run(db, `CREATE TABLE t (name text COLLATE "unicode" PRIMARY KEY, tag text COLLATE "unicode")`);
  run(db, `CREATE INDEX t_tag_idx ON t (tag)`);
  // Inserted out of collation order; stored in collation order ('a' < 'z' by the sort key).
  run(db, `INSERT INTO t VALUES ('z', 'a')`);
  run(db, `INSERT INTO t VALUES ('a', 'b')`);
  return db;
}

// collationArrayTableDB builds collation_array_table.jed (format v36): a collated text[] PRIMARY KEY
// + a collated text[] secondary index. Each present element of both keys stores its `unicode` sort
// key (encoding.md §2.14), so the rows are stored {a} < {a,Z} < {A} < {b}. Must match the Ruby
// reference's COLLATION_ARRAY_TABLE.
function collationArrayTableDB(): Engine {
  const db = goldenDb();
  run(db, `CREATE TABLE t (k text[] COLLATE "unicode" PRIMARY KEY, tags text[] COLLATE "unicode")`);
  run(db, `CREATE INDEX t_tags_idx ON t (tags)`);
  // Inserted in collation key order — the tree shape the Ruby reference builds.
  run(db, `INSERT INTO t VALUES ('{a}', NULL)`);
  run(db, `INSERT INTO t VALUES ('{a,Z}', '{a}')`);
  run(db, `INSERT INTO t VALUES ('{A}', '{b,NULL}')`);
  run(db, `INSERT INTO t VALUES ('{b}', '{z}')`);
  return db;
}

// jsonTableDB has a json column (verbatim text body, type_code 18 — spec/design/json.md §4). The
// stored bytes are the input text exactly (whitespace/key-order preserved), so this pins the
// length-prefixed text-shaped json body. Pins json_table.jed cross-core.
function jsonTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, j json)");
  run(db, `INSERT INTO t VALUES (1, '{"a": 1}')`);
  run(db, `INSERT INTO t VALUES (2, '[1, 2, 3]')`);
  run(db, "INSERT INTO t VALUES (3, NULL)");
  return db;
}

// jsonpathTableDB has jsonpath values (format v75, spec/design/jsonpath.md §1): a jsonpath column, a
// jsonpath[] column and a composite field of jsonpath, each stored as the path's canonical text exactly
// as a json value is. The inputs are not canonical ('$.a' is stored as $."a"), so this pins that the
// stored text is the compiler's rendering. Pins jsonpath_table.jed.
function jsonpathTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TYPE pathrow AS (label text, path jsonpath)");
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, p jsonpath, ps jsonpath[], r pathrow)");
  run(db, `INSERT INTO t VALUES (1, '$.a', '{"$.b","strict $.c[*]"}', ROW('x', '$ ? (@ > 1)'))`);
  run(db, "INSERT INTO t VALUES (2, NULL, '{}', NULL)");
  run(db, `INSERT INTO t VALUES (3, 'lax $.a.b[1 to last]', '{"$.x",NULL}', ROW('y', NULL))`);
  return db;
}

// jsonbTableDB has a jsonb column (the canonical tagged-node tree, type_code 19 —
// spec/design/json.md §2). The rows exercise every node tag: an object (NTAG_OBJECT, canonical key
// order a,b) with a number (NTAG_NUMBER), a nested array (NTAG_ARRAY) of a boolean TRUE (NTAG_TRUE)
// and JSON null (NTAG_NULL); a bare string (NTAG_STRING); a bare number; and a SQL NULL (the lone
// 0x01 presence tag, distinct from a JSON null node). Pins jsonb_table.jed.
function jsonbTableDB(): Engine {
  const db = goldenDb();
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, j jsonb)");
  run(db, `INSERT INTO t VALUES (1, '{"a": 1, "b": [true, null]}')`);
  run(db, `INSERT INTO t VALUES (2, '"hello"')`);
  run(db, "INSERT INTO t VALUES (3, '42')");
  run(db, "INSERT INTO t VALUES (4, NULL)");
  return db;
}

// WRITE side: serializing the in-memory database reproduces the golden byte-exactly.
test("write matches goldens (byte-identical to Rust/Go/Ruby)", () => {
  const cases: { name: string; build: () => Engine }[] = [
    { name: "empty_db.jed", build: () => goldenDb() },
    { name: "overflow_table.jed", build: overflowTableDB },
    { name: "compressed_table.jed", build: compressedTableDB },
    { name: "one_table_empty.jed", build: oneTableEmptyDB },
    { name: "row_count_table.jed", build: rowCountTableDB },
    { name: "statistics_table.jed", build: statisticsTableDB },
    { name: "statistics_decimal_table.jed", build: statisticsDecimalTableDB },
    { name: "statistics_terms_table.jed", build: statisticsTermsTableDB },
    { name: "pk_table.jed", build: pkTableDB },
    { name: "text_table.jed", build: textTableDB },
    { name: "varchar_table.jed", build: varcharTableDB },
    { name: "bool_table.jed", build: boolTableDB },
    { name: "bool_pk_table.jed", build: boolPkTableDB },
    { name: "decimal_table.jed", build: decimalTableDB },
    { name: "decimal_fixed_table.jed", build: decimalFixedTableDB },
    { name: "decimal_wide_table.jed", build: decimalWideTableDB },
    { name: "compact_leaf_table.jed", build: compactLeafTableDB },
    { name: "multiway_split.jed", build: multiwaySplitDB },
    { name: "bytea_table.jed", build: byteaTableDB },
    { name: "text_pk_table.jed", build: textPkTableDB },
    { name: "bytea_pk_table.jed", build: byteaPkTableDB },
    { name: "decimal_pk_table.jed", build: decimalPkTableDB },
    { name: "uuid_table.jed", build: uuidTableDB },
    { name: "default_table.jed", build: defaultTableDB },
    { name: "default_expr_table.jed", build: defaultExprTableDB },
    { name: "container_default_table.jed", build: containerDefaultTableDB },
    { name: "varbytes_length_table.jed", build: varbytesLengthTableDB },
    { name: "generated_table.jed", build: generatedTableDB },
    { name: "generated_virtual_table.jed", build: generatedVirtualTableDB },
    { name: "timestamp_table.jed", build: timestampTableDB },
    { name: "date_table.jed", build: dateTableDB },
    { name: "timestamptz_table.jed", build: timestamptzTableDB },
    { name: "interval_table.jed", build: intervalTableDB },
    { name: "interval_pk_table.jed", build: intervalPkTableDB },
    { name: "float64_table.jed", build: float64TableDB },
    { name: "float32_table.jed", build: float32TableDB },
    { name: "float64_pk_table.jed", build: float64PkTableDB },
    { name: "float32_pk_table.jed", build: float32PkTableDB },
    { name: "nopk_table.jed", build: nopkTableDB },
    { name: "composite_pk_table.jed", build: compositePKTableDB },
    { name: "check_table.jed", build: checkTableDB },
    { name: "index_table.jed", build: indexTableDB },
    { name: "unique_table.jed", build: uniqueTableDB },
    { name: "expr_index_table.jed", build: exprIndexTableDB },
    { name: "partial_index_table.jed", build: partialIndexTableDB },
    { name: "ordered_index_table.jed", build: orderedIndexTableDB },
    { name: "timezone_index_table.jed", build: timezoneIndexTableDB },
    { name: "hostfunc_index_table.jed", build: hostfuncIndexTableDB },
    { name: "hostfunc_check_table.jed", build: hostfuncCheckTableDB },
    { name: "hostfunc_generated_table.jed", build: hostfuncGeneratedTableDB },
    { name: "hostfunc_generic_index_table.jed", build: hostfuncGenericIndexTableDB },
    { name: "gin_array_table.jed", build: ginArrayTableDB },
    { name: "gin_gap_table.jed", build: ginGapTableDB },
    { name: "gin_uuid_table.jed", build: ginUuidTableDB },
    { name: "gin_float_table.jed", build: ginFloatTableDB },
    { name: "gin_interval_table.jed", build: ginIntervalTableDB },
    { name: "gin_jsonb_table.jed", build: ginJsonbTableDB },
    { name: "gin_multi_table.jed", build: ginMultiTableDB },
    { name: "gin_text_table.jed", build: ginTextTableDB },
    { name: "gin_decimal_bytea_table.jed", build: ginDecimalByteaTableDB },
    { name: "fk_table.jed", build: fkTableDB },
    { name: "composite_type_table.jed", build: compositeTypeTableDB },
    { name: "temporal_typmod_table.jed", build: temporalTypmodTableDB },
    { name: "composite_key_table.jed", build: compositeKeyTableDB },
    { name: "enum_table.jed", build: enumTableDB },
    { name: "domain_table.jed", build: domainTableDB },
    { name: "function_table.jed", build: functionTableDB },
    { name: "operator_table.jed", build: operatorTableDB },
    { name: "set_function_table.jed", build: setFunctionTableDB },
    { name: "window_function_table.jed", build: windowFunctionTableDB },
    { name: "array_typmod_table.jed", build: arrayTypmodTableDB },
    { name: "bpchar_table.jed", build: bpcharTableDB },
    { name: "time_table.jed", build: timeTableDB },
    { name: "nested_composite_table.jed", build: nestedCompositeTableDB },
    { name: "sequence_table.jed", build: sequenceTableDB },
    { name: "serial_table.jed", build: serialTableDB },
    { name: "identity_table.jed", build: identityTableDB },
    { name: "view_table.jed", build: viewTableDB },
    { name: "matview_table.jed", build: matviewTableDB },
    { name: "view_options_table.jed", build: viewOptionsTableDB },
    { name: "collation_table.jed", build: collationTableDB },
    { name: "collation_pk_table.jed", build: collationPKTableDB },
    { name: "collation_array_table.jed", build: collationArrayTableDB },
    { name: "array_table.jed", build: arrayTableDB },
    { name: "range_table.jed", build: rangeTableDB },
    { name: "range_pk_table.jed", build: rangePkTableDB },
    { name: "array_pk_table.jed", build: arrayPkTableDB },
    { name: "gist_range_table.jed", build: gistRangeTableDB },
    { name: "gist_scalar_table.jed", build: gistScalarTableDB },
    { name: "gist_expression_table.jed", build: gistExpressionTableDB },
    { name: "gist_exclude_table.jed", build: gistExcludeTableDB },
    { name: "exclude_followon_table.jed", build: excludeFollowonTableDB },
    { name: "gist_followon_table.jed", build: gistFollowonTableDB },
    { name: "array_composite_table.jed", build: arrayCompositeTableDB },
    { name: "composite_array_field_table.jed", build: compositeArrayFieldTableDB },
    { name: "composite_range_field_table.jed", build: compositeRangeFieldTableDB },
    { name: "json_table.jed", build: jsonTableDB },
    { name: "jsonb_table.jed", build: jsonbTableDB },
    { name: "jsonpath_table.jed", build: jsonpathTableDB },
    { name: "tall_tree.jed", build: tallTreeDB },
    { name: "max_sep_table.jed", build: maxSepTableDB },
  ];
  for (const c of cases) {
    const image = toImage(c.build(), goldenPageSizeOf(c.name), 1n);
    const want = fixture(c.name);
    assert.ok(
      bytesEqual(image, want),
      `${c.name}: serialized bytes differ (got ${image.length} B, want ${want.length} B)`,
    );
  }
});

// READ side: loading a golden reproduces the same rows the builder produced. The
// torn-meta goldens must read through the valid slot to the pk_table content.
test("read goldens reproduces rows", () => {
  const cases: { name: string; build: () => Engine; table: string }[] = [
    { name: "one_table_empty.jed", build: oneTableEmptyDB, table: "t" },
    { name: "row_count_table.jed", build: rowCountTableDB, table: "t" },
    { name: "overflow_table.jed", build: overflowTableDB, table: "t" },
    { name: "compressed_table.jed", build: compressedTableDB, table: "t" },
    { name: "pk_table.jed", build: pkTableDB, table: "t" },
    { name: "text_table.jed", build: textTableDB, table: "t" },
    { name: "varchar_table.jed", build: varcharTableDB, table: "t" },
    { name: "bool_table.jed", build: boolTableDB, table: "t" },
    { name: "bool_pk_table.jed", build: boolPkTableDB, table: "t" },
    { name: "decimal_table.jed", build: decimalTableDB, table: "t" },
    { name: "decimal_fixed_table.jed", build: decimalFixedTableDB, table: "t" },
    { name: "decimal_wide_table.jed", build: decimalWideTableDB, table: "t" },
    { name: "decimal_wide_table.jed", build: decimalWideTableDB, table: "u" },
    { name: "compact_leaf_table.jed", build: compactLeafTableDB, table: "t" },
    { name: "compact_leaf_table.jed", build: compactLeafTableDB, table: "u" },
    { name: "multiway_split.jed", build: multiwaySplitDB, table: "a" },
    { name: "multiway_split.jed", build: multiwaySplitDB, table: "b" },
    { name: "bytea_table.jed", build: byteaTableDB, table: "t" },
    { name: "text_pk_table.jed", build: textPkTableDB, table: "t" },
    { name: "bytea_pk_table.jed", build: byteaPkTableDB, table: "t" },
    { name: "decimal_pk_table.jed", build: decimalPkTableDB, table: "t" },
    { name: "uuid_table.jed", build: uuidTableDB, table: "t" },
    { name: "default_table.jed", build: defaultTableDB, table: "t" },
    { name: "default_expr_table.jed", build: defaultExprTableDB, table: "t" },
    { name: "container_default_table.jed", build: containerDefaultTableDB, table: "t" },
    { name: "varbytes_length_table.jed", build: varbytesLengthTableDB, table: "t" },
    { name: "varbytes_length_table.jed", build: varbytesLengthTableDB, table: "u" },
    { name: "generated_table.jed", build: generatedTableDB, table: "t" },
    { name: "generated_virtual_table.jed", build: generatedVirtualTableDB, table: "t" },
    { name: "timestamp_table.jed", build: timestampTableDB, table: "t" },
    { name: "date_table.jed", build: dateTableDB, table: "t" },
    { name: "timestamptz_table.jed", build: timestamptzTableDB, table: "t" },
    { name: "interval_table.jed", build: intervalTableDB, table: "t" },
    { name: "interval_pk_table.jed", build: intervalPkTableDB, table: "t" },
    { name: "float64_table.jed", build: float64TableDB, table: "t" },
    { name: "float32_table.jed", build: float32TableDB, table: "t" },
    { name: "float64_pk_table.jed", build: float64PkTableDB, table: "fk" },
    { name: "float32_pk_table.jed", build: float32PkTableDB, table: "fk" },
    { name: "nopk_table.jed", build: nopkTableDB, table: "r" },
    { name: "composite_pk_table.jed", build: compositePKTableDB, table: "t" },
    { name: "check_table.jed", build: checkTableDB, table: "t" },
    { name: "index_table.jed", build: indexTableDB, table: "t" },
    { name: "unique_table.jed", build: uniqueTableDB, table: "t" },
    { name: "expr_index_table.jed", build: exprIndexTableDB, table: "t" },
    { name: "partial_index_table.jed", build: partialIndexTableDB, table: "t" },
    { name: "ordered_index_table.jed", build: orderedIndexTableDB, table: "t" },
    { name: "timezone_index_table.jed", build: timezoneIndexTableDB, table: "t" },
    { name: "hostfunc_index_table.jed", build: hostfuncIndexTableDB, table: "t" },
    { name: "hostfunc_check_table.jed", build: hostfuncCheckTableDB, table: "t" },
    { name: "hostfunc_generated_table.jed", build: hostfuncGeneratedTableDB, table: "t" },
    { name: "hostfunc_generic_index_table.jed", build: hostfuncGenericIndexTableDB, table: "t" },
    { name: "gin_array_table.jed", build: ginArrayTableDB, table: "t" },
    { name: "gin_gap_table.jed", build: ginGapTableDB, table: "t" },
    { name: "gin_uuid_table.jed", build: ginUuidTableDB, table: "t" },
    { name: "gin_float_table.jed", build: ginFloatTableDB, table: "t" },
    { name: "gin_interval_table.jed", build: ginIntervalTableDB, table: "t" },
    { name: "gin_jsonb_table.jed", build: ginJsonbTableDB, table: "t" },
    { name: "gin_multi_table.jed", build: ginMultiTableDB, table: "t" },
    { name: "gin_text_table.jed", build: ginTextTableDB, table: "t" },
    { name: "gin_decimal_bytea_table.jed", build: ginDecimalByteaTableDB, table: "t" },
    { name: "fk_table.jed", build: fkTableDB, table: "c" },
    { name: "composite_type_table.jed", build: compositeTypeTableDB, table: "t" },
    { name: "temporal_typmod_table.jed", build: temporalTypmodTableDB, table: "t" },
    { name: "temporal_typmod_table.jed", build: temporalTypmodTableDB, table: "u" },
    { name: "temporal_typmod_table.jed", build: temporalTypmodTableDB, table: "v" },
    { name: "composite_key_table.jed", build: compositeKeyTableDB, table: "t" },
    { name: "nested_composite_table.jed", build: nestedCompositeTableDB, table: "t" },
    { name: "sequence_table.jed", build: sequenceTableDB, table: "t" },
    { name: "serial_table.jed", build: serialTableDB, table: "t" },
    { name: "identity_table.jed", build: identityTableDB, table: "t" },
    { name: "view_table.jed", build: viewTableDB, table: "t" },
    { name: "function_table.jed", build: functionTableDB, table: "t" },
    { name: "operator_table.jed", build: operatorTableDB, table: "t" },
    { name: "set_function_table.jed", build: setFunctionTableDB, table: "t" },
    { name: "window_function_table.jed", build: windowFunctionTableDB, table: "t" },
    { name: "time_table.jed", build: timeTableDB, table: "t" },
    { name: "time_table.jed", build: timeTableDB, table: "v" },
    { name: "matview_table.jed", build: matviewTableDB, table: "mv" },
    { name: "view_options_table.jed", build: viewOptionsTableDB, table: "t" },
    { name: "collation_table.jed", build: collationTableDB, table: "t" },
    { name: "collation_pk_table.jed", build: collationPKTableDB, table: "t" },
    { name: "collation_array_table.jed", build: collationArrayTableDB, table: "t" },
    { name: "array_table.jed", build: arrayTableDB, table: "t" },
    { name: "range_table.jed", build: rangeTableDB, table: "t" },
    { name: "range_pk_table.jed", build: rangePkTableDB, table: "t" },
    { name: "array_pk_table.jed", build: arrayPkTableDB, table: "k" },
    { name: "gist_range_table.jed", build: gistRangeTableDB, table: "t" },
    { name: "gist_scalar_table.jed", build: gistScalarTableDB, table: "t" },
    { name: "gist_expression_table.jed", build: gistExpressionTableDB, table: "t" },
    { name: "gist_exclude_table.jed", build: gistExcludeTableDB, table: "booking" },
    { name: "exclude_followon_table.jed", build: excludeFollowonTableDB, table: "t" },
    { name: "gist_followon_table.jed", build: gistFollowonTableDB, table: "t" },
    { name: "array_composite_table.jed", build: arrayCompositeTableDB, table: "t" },
    { name: "composite_array_field_table.jed", build: compositeArrayFieldTableDB, table: "t" },
    { name: "composite_range_field_table.jed", build: compositeRangeFieldTableDB, table: "t" },
    { name: "json_table.jed", build: jsonTableDB, table: "t" },
    { name: "jsonb_table.jed", build: jsonbTableDB, table: "t" },
    { name: "jsonpath_table.jed", build: jsonpathTableDB, table: "t" },
    { name: "tall_tree.jed", build: tallTreeDB, table: "t" },
    { name: "max_sep_table.jed", build: maxSepTableDB, table: "m" },
    { name: "torn_meta_slot0.jed", build: pkTableDB, table: "t" },
    { name: "torn_meta_slot1.jed", build: pkTableDB, table: "t" },
  ];
  for (const c of cases) {
    const loaded = loadEngine(fixture(c.name), GOLDEN_ENV);
    assert.deepStrictEqual(
      loaded.rowsInKeyOrder(c.table),
      c.build().rowsInKeyOrder(c.table),
      `${c.name}: rows`,
    );
  }
  // Empty database: zero tables, and a missing table reads as absent.
  const empty = loadEngine(fixture("empty_db.jed"), GOLDEN_ENV);
  assert.equal(empty.table("t"), undefined, "empty_db should have no tables");
});

// READ side, FK match type: the v40 match_full bit of the actions byte decodes exactly — only
// c_x_y_fkey is MATCH FULL (a rows-only check cannot see it).
test("read golden fk match full", () => {
  const loaded = loadEngine(fixture("fk_table.jed"), GOLDEN_ENV);
  const c = loaded.table("c");
  assert.ok(c, "table c missing");
  assert.deepStrictEqual(
    c!.fks.map((fk) => [fk.name, fk.matchFull]),
    [
      ["c_code_fk", false],
      ["c_mgr_fkey", false],
      ["c_pid_fkey", false],
      ["c_x_y_fkey", true],
    ],
  );
});

// READ side, catalog detail: column names, types, and flags survive exactly.
test("read golden reconstructs catalog", () => {
  const loaded = loadEngine(fixture("pk_table.jed"), GOLDEN_ENV);
  const tbl = loaded.table("t");
  assert.ok(tbl, "table t missing");
  assert.equal(tbl!.name, "t");
  assert.equal(tbl!.columns.length, 2);
  const [id, v] = tbl!.columns;
  assert.deepStrictEqual(id, {
    name: "id",
    type: scalarT("i32"),
    decimal: null,
    varcharLen: null,
    temporal: null,
    primaryKey: true,
    notNull: true,
    default: null,
    defaultExpr: null,
    identity: null,
    collation: null,
  });
  assert.deepStrictEqual(v, {
    name: "v",
    type: scalarT("i16"),
    decimal: null,
    varcharLen: null,
    temporal: null,
    primaryKey: false,
    notNull: false,
    default: null,
    defaultExpr: null,
    identity: null,
    collation: null,
  });
  // A NULL value round-trips (id 3's v).
  const rows = loaded.rowsInKeyOrder("t");
  assert.deepStrictEqual(rows[2], [{ kind: "int", int: 3n }, { kind: "null" }]);
});

// A no-PK table's monotonic rowid counter must be reconstructed on load, so inserts
// after a load don't collide with persisted rowids (the step-6 mutation fix).
test("rowid counter survives load", () => {
  const image = toImage(nopkTableDB(), GOLDEN_PAGE_SIZE, 1n); // existing rows take rowids 0, 1, 2
  const loaded = loadEngine(image, GOLDEN_ENV);
  // The next insert must get rowid 3, not 0 — otherwise it collides (23505).
  execute(loaded, "INSERT INTO r VALUES (10, 100)");
  assert.equal(loaded.rowsInKeyOrder("r").length, 4);
});

test("rowid loads only the last leaf", () => {
  const db = new Engine(GOLDEN_ENV);
  execute(db, "CREATE TABLE r (v i64)");
  execute(db, "INSERT INTO r SELECT g FROM generate_series(1,4096) g");
  execute(db, "DELETE FROM r WHERE v=1");
  const loaded = loadEngine(toImage(db, 8192, 1n), GOLDEN_ENV);
  assert.equal(residentLeaves(loaded), 1);
  // The maximum key equals the count after the delete.
  execute(loaded, "INSERT INTO r VALUES (4097)");
  assert.equal(loaded.rowsInKeyOrder("r").length, 4096);
});

// A column DEFAULT survives serialize→load: a fresh INSERT omitting the defaulted columns
// applies the *persisted* defaults — proving the default value (not just its byte length)
// round-trips through the catalog (constraints.md §2).
test("default survives load", () => {
  const loaded = loadEngine(fixture("default_table.jed"), GOLDEN_ENV);
  run(loaded, "INSERT INTO t (id) VALUES (3)");
  const rows = loaded.rowsInKeyOrder("t")!;
  const last = rows[rows.length - 1]!;
  // id=3 takes every persisted default: n=0, note='none', maybe=NULL, req=7, plain=NULL.
  assert.deepStrictEqual(last[0], { kind: "int", int: 3n });
  assert.deepStrictEqual(last[1], { kind: "int", int: 0n });
  assert.deepStrictEqual(last[2], { kind: "text", text: "none" });
  assert.deepStrictEqual(last[3], { kind: "null" });
  assert.deepStrictEqual(last[4], { kind: "int", int: 7n });
  assert.deepStrictEqual(last[6], { kind: "null" });
});

// The default 8 KiB page size also round-trips, and re-serializing is deterministic. Built at 8192
// so the in-memory tree is sized for it (fan-out tracks the page size — format.md).
test("round trip at default page size", () => {
  const db = new Engine(GOLDEN_ENV);
  db.pageSize = 8192;
  run(db, "CREATE TABLE t (id i32 PRIMARY KEY, v i16)");
  for (let i = 1; i <= 20; i++) {
    const v = i === 3 ? "NULL" : `${i * 10}`;
    run(db, `INSERT INTO t VALUES (${i}, ${v})`);
  }
  const image = toImage(db, 8192, 1n);
  const loaded = loadEngine(image, GOLDEN_ENV);
  assert.deepStrictEqual(loaded.rowsInKeyOrder("t"), db.rowsInKeyOrder("t"));
  assert.ok(bytesEqual(toImage(loaded, 8192, 1n), image), "re-serialized bytes differ");
});

test("crc32 known vector", () => {
  assert.equal(crc32Ieee(new TextEncoder().encode("123456789")), 0xcbf43926);
});

test("serialize is deterministic", () => {
  const db = pkTableDB();
  assert.ok(bytesEqual(toImage(db, GOLDEN_PAGE_SIZE, 1n), toImage(db, GOLDEN_PAGE_SIZE, 1n)));
});

test("persisted row count tracks DML and rollback", () => {
  const db = loadEngine(fixture("row_count_table.jed"), GOLDEN_ENV);
  const count = (): bigint => db.committed.store("t").count()!;

  assert.equal(count(), 3n, "v28 catalog count restored on open");
  run(db, "INSERT INTO t VALUES (4)");
  assert.equal(count(), 4n);
  run(db, "UPDATE t SET id = 40 WHERE id = 4");
  assert.equal(count(), 4n, "primary-key rewrite is count-neutral");
  assert.throws(() => run(db, "INSERT INTO t VALUES (40)"));
  assert.equal(count(), 4n, "failed statement restores the count");
  run(db, "DELETE FROM t WHERE id = 40");
  assert.equal(count(), 3n);

  run(db, "BEGIN READ WRITE");
  run(db, "INSERT INTO t VALUES (5)");
  assert.equal(db.session.tx!.working.store("t").count(), 4n);
  run(db, "ROLLBACK");
  assert.equal(count(), 3n, "rollback restores root and count together");

  run(db, "CREATE TEMP TABLE tt (id i32 PRIMARY KEY)");
  run(db, "INSERT INTO tt VALUES (1), (2)");
  assert.equal(db.session.tempCommitted.store("tt").count(), 2n);
  run(db, "BEGIN READ WRITE");
  run(db, "INSERT INTO tt VALUES (3)");
  assert.equal(db.session.tx!.tempWorking.store("tt").count(), 3n);
  run(db, "ROLLBACK");
  assert.equal(db.session.tempCommitted.store("tt").count(), 2n);

  const reopened = loadEngine(toImage(db, GOLDEN_PAGE_SIZE, 2n), GOLDEN_ENV);
  assert.equal(reopened.committed.store("t").count(), 3n);
  run(reopened, "DELETE FROM t");
  assert.equal(reopened.committed.store("t").count(), 0n);
  const zero = loadEngine(toImage(reopened, GOLDEN_PAGE_SIZE, 3n), GOLDEN_ENV);
  assert.equal(zero.committed.store("t").count(), 0n);
});

test("table row-count root invariant is rejected", () => {
  const image = fixture("row_count_table.jed");
  const rootPage = new DataView(image.buffer, image.byteOffset, image.byteLength).getUint32(
    20,
    false,
  );
  const pageStart = rootPage * GOLDEN_PAGE_SIZE;
  const pattern = Uint8Array.of(0, 0, 0, 2, 0, 0, 0, 0, 0, 0, 0, 3);
  const matches: number[] = [];
  for (let i = pageStart + 16; i <= pageStart + GOLDEN_PAGE_SIZE - pattern.length; i++) {
    if (pattern.every((b, j) => image[i + j] === b)) matches.push(i);
  }
  assert.deepStrictEqual(matches.length, 1, "locate the fixture's root/count tail uniquely");
  image.fill(0, matches[0]! + 4, matches[0]! + 12);

  // Refresh the catalog page CRC after forging a structurally inconsistent, checksum-valid page.
  const covered = new Uint8Array(GOLDEN_PAGE_SIZE - 4);
  covered.set(image.subarray(pageStart, pageStart + 12), 0);
  covered.set(image.subarray(pageStart + 16, pageStart + GOLDEN_PAGE_SIZE), 12);
  new DataView(image.buffer, image.byteOffset, image.byteLength).setUint32(
    pageStart + 12,
    crc32Ieee(covered),
    false,
  );
  assert.throws(
    () => loadEngine(image, GOLDEN_ENV),
    (e: unknown) => e instanceof Error && e.message.startsWith("XX001"),
  );
});

test("fixed-width decimal goldens load and re-serialize byte-identically", () => {
  // The read side of format v51: a leaf's 2/4/8-byte decimal slots, and statistics values of such a
  // column in the self-describing decimal codec (a single-value context, never the slot).
  for (const name of ["decimal_fixed_table.jed", "statistics_decimal_table.jed"]) {
    const image = fixture(name);
    const loaded = loadEngine(image, GOLDEN_ENV);
    assert.ok(bytesEqual(toImage(loaded, GOLDEN_PAGE_SIZE, 1n), image), `${name}: bytes differ`);
  }
});

test("statistics semantic corruption is rejected", () => {
  const image = fixture("statistics_table.jed");
  // The fresh table's column-0 summary: its key carries its kind, table and column, and its body
  // leads with the flags byte (distribution alone), then the four i64 counts. The body is found as
  // this core encodes it. Refresh the page CRC so the reserved flag reaches the statistics decoder
  // instead of failing at the checksum guard.
  const snap = loadEngine(image.slice(), GOLDEN_ENV).committed;
  const summary = statisticsColumnEntries(snap, "fresh", 0, snap.columnStatistics("fresh", 0)!)[0]!;
  const body = catStatsBody(summary);
  assert.equal(body[0], 2, "the summary's flags byte is distribution alone");
  const pattern = body.subarray(0, 1 + 32);
  const matches: number[] = [];
  for (let i = 0; i <= image.length - pattern.length; i++) {
    if (pattern.every((byte, j) => image[i + j] === byte)) matches.push(i);
  }
  assert.equal(matches.length, 1, "locate one statistics summary");
  const flags = matches[0]!;
  image[flags] = 0x80;
  const pageStart = Math.floor(flags / GOLDEN_PAGE_SIZE) * GOLDEN_PAGE_SIZE;
  const covered = new Uint8Array(GOLDEN_PAGE_SIZE - 4);
  covered.set(image.subarray(pageStart, pageStart + 12), 0);
  covered.set(image.subarray(pageStart + 16, pageStart + GOLDEN_PAGE_SIZE), 12);
  new DataView(image.buffer, image.byteOffset, image.byteLength).setUint32(
    pageStart + 12,
    crc32Ieee(covered),
    false,
  );
  assert.throws(
    () => loadEngine(image, GOLDEN_ENV),
    (error: unknown) => error instanceof Error && error.message.startsWith("XX001"),
  );
});

// rows runs a query against an engine and returns its result rows.
function rows(db: Engine, sql: string): Value[][] {
  const out = execute(db, sql);
  assert.equal(out.kind, "query", sql);
  return out.kind === "query" ? out.rows : [];
}

// refreshPageCrc recomputes the per-page CRC of the page containing byte `at` after a forged edit,
// so the edit reaches the catalog decoder instead of failing at the checksum guard.
function refreshPageCrc(image: Uint8Array, at: number, pageSize = GOLDEN_PAGE_SIZE): void {
  const pageStart = Math.floor(at / pageSize) * pageSize;
  const covered = new Uint8Array(pageSize - 4);
  covered.set(image.subarray(pageStart, pageStart + 12), 0);
  covered.set(image.subarray(pageStart + 16, pageStart + pageSize), 12);
  new DataView(image.buffer, image.byteOffset, image.byteLength).setUint32(
    pageStart + 12,
    crc32Ieee(covered),
    false,
  );
}

// findBytes returns the offset of the unique occurrence of `pattern` in `image`.
function findBytes(image: Uint8Array, pattern: Uint8Array): number {
  const matches: number[] = [];
  for (let i = 0; i <= image.length - pattern.length; i++) {
    if (pattern.every((b, j) => image[i + j] === b)) matches.push(i);
  }
  assert.equal(matches.length, 1, "locate the pattern uniquely");
  return matches[0]!;
}

const text = (s: string): Value => ({ kind: "text", text: s });

// Loading view_table.jed restores the three views: their stored text and columns, and reading each
// one (spec/design/views.md §3/§4).
test("view golden reads back", () => {
  const db = loadEngine(fixture("view_table.jed"), GOLDEN_ENV);
  assert.deepStrictEqual(rows(db, "SELECT name, definition FROM jed_views ORDER BY name"), [
    [text("n"), text("select count ( * ) as c from t")],
    [text("v"), text('select "t" . "a" , "t" . "b" from t where a > 0')],
    [text("w"), text("select a from v")],
  ]);
  assert.deepStrictEqual(rows(db, "SELECT x FROM w ORDER BY x"), [[intValue(1n)], [intValue(2n)]]);
  assert.deepStrictEqual(rows(db, "SELECT c FROM n"), [[intValue(2n)]]);
  assert.deepStrictEqual(rows(db, "SELECT name, check_option FROM jed_views ORDER BY name"), [
    [text("n"), text("NONE")],
    [text("v"), text("CASCADED")],
    [text("w"), text("LOCAL")],
  ]);
});

// Loading matview_table.jed restores both materialized views: the rows, the populated state, the
// index, and the view over one (materialized-views.md §5).
test("matview golden reads back", () => {
  const db = loadEngine(fixture("matview_table.jed"), GOLDEN_ENV);
  assert.deepStrictEqual(
    rows(db, "SELECT name, definition, populated FROM jed_matviews ORDER BY name"),
    [
      [text("mv"), text("select a , b from t where a > 1"), boolValue(true)],
      [text("mz"), text('select "t" . "a" , "t" . "b" from t'), boolValue(false)],
    ],
  );
  assert.deepStrictEqual(rows(db, "SELECT a FROM w ORDER BY a"), [[intValue(2n)], [intValue(3n)]]);
  assert.throws(
    () => execute(db, "SELECT * FROM mz"),
    (e: unknown) => e instanceof Error && e.message.startsWith("55000"),
  );
  assert.deepStrictEqual(rows(db, "SELECT name FROM jed_indexes WHERE table_name = 'mv'"), [
    [text("mv_a")],
  ]);
  run(db, "REFRESH MATERIALIZED VIEW mz");
  assert.deepStrictEqual(rows(db, "SELECT count(*) FROM mz"), [[intValue(3n)]]);
});

// A view entry flagged populated but not materialized is corruption (XX001, format.md *A
// materialized view*).
test("matview populated without materialized is rejected", () => {
  const image = fixture("matview_table.jed");
  // mz's entry ends with its definition, its one dependency (kind 0, "t", columns "a" and "b"),
  // check_option 0, and view_flags 4 (materialized, unpopulated).
  const ends = new TextEncoder().encode('select "t" . "a" , "t" . "b" from t');
  const flagsAt = findBytes(image, ends) + ends.length + 2 + 1 + 3 + 2 + 3 + 3 + 1;
  assert.equal(image[flagsAt], 4);
  image[flagsAt] = 8;
  refreshPageCrc(image, flagsAt);
  assert.throws(
    () => loadEngine(image, GOLDEN_ENV),
    (e: unknown) => e instanceof Error && e.message.startsWith("XX001"),
  );
});

// Loading view_options_table.jed restores the defaults, options, and the long view.
test("view options golden reads back", () => {
  const db = loadEngine(fixture("view_options_table.jed"), GOLDEN_ENV);
  assert.deepStrictEqual(
    rows(db, "SELECT name, security_barrier, security_invoker FROM jed_views ORDER BY name"),
    [
      [text("d"), boolValue(true), boolValue(true)],
      [text("long_v"), boolValue(false), boolValue(false)],
    ],
  );
  assert.deepStrictEqual(
    rows(
      db,
      "SELECT name, column_default FROM jed_columns WHERE table_name = 'd' ORDER BY ordinal",
    ),
    [
      [text("a"), text("1 + 1")],
      [text("b"), text("'z'")],
      [text("n"), { kind: "null" }],
      [text("x"), { kind: "null" }],
    ],
  );
  assert.deepStrictEqual(rows(db, "SELECT c30 FROM long_v"), [[intValue(30n)]]);
});

// A view entry's check_option byte outside 0–2 is corruption (XX001, format.md *View entry*).
test("view unknown check option is rejected", () => {
  const image = fixture("view_table.jed");
  // View n's entry ends with its one dependency (kind 0, "t", zero columns), then check_option 0.
  const ends = new TextEncoder().encode("select count ( * ) as c from t");
  const optionAt = findBytes(image, ends) + ends.length + 2 + 6; // after dep_count and the dependency
  assert.equal(image[optionAt], 0);
  image[optionAt] = 3;
  refreshPageCrc(image, optionAt);
  assert.throws(
    () => loadEngine(image, GOLDEN_ENV),
    (e: unknown) => e instanceof Error && e.message.startsWith("XX001"),
  );
});

// A stored view definition this binary cannot parse is not corruption: the load keeps the view,
// unparsed, and only a use of it is XX003 (spec/design/unparsable-definitions.md §3.1).
test("view unparsable definition loads", () => {
  const image = fixture("view_table.jed");
  // Replace the `a` in view w's `select a from v` with `(`, keeping its length.
  const at = findBytes(image, new TextEncoder().encode("select a from v"));
  image[at + 7] = "(".charCodeAt(0);
  refreshPageCrc(image, at);
  const db = loadEngine(image, GOLDEN_ENV);
  assert.throws(
    () => execute(db, "SELECT x FROM w"),
    (e: unknown) => e instanceof Error && e.message.startsWith("XX003"),
  );
  assert.deepStrictEqual(rows(db, "SELECT c FROM n"), [[intValue(2n)]]);
});

// The unparsable-definitions fixture loads, and serializing what was loaded reproduces it byte for
// byte: an unparsed object's text, and the rest of its entry, are written back unchanged
// (spec/design/unparsable-definitions.md §2).
test("unparsable definitions round trip", () => {
  for (const name of ["unparsable_definitions.jed", "unparsable_gist_expression.jed"]) {
    const image = fixture(name);
    const loaded = loadEngine(image, GOLDEN_ENV);
    assert.ok(bytesEqual(toImage(loaded, GOLDEN_PAGE_SIZE, 1n), image), name);
  }
});

// A dependency on a missing table is corruption (XX001): the loader checks every dependency names
// an existing relation of its kind (format.md *View entry*).
test("view dangling dependency is rejected", () => {
  const image = fixture("view_table.jed");
  // View n's dependency entry: kind 0, name "t" (u16 1), zero columns — renamed to "u".
  const ends = new TextEncoder().encode("select count ( * ) as c from t");
  const depAt = findBytes(image, ends) + ends.length + 2; // after the u16 dep_count
  assert.deepStrictEqual([...image.subarray(depAt, depAt + 6)], [0, 0, 1, "t".charCodeAt(0), 0, 0]);
  image[depAt + 3] = "u".charCodeAt(0);
  refreshPageCrc(image, depAt);
  assert.throws(
    () => loadEngine(image, GOLDEN_ENV),
    (e: unknown) => e instanceof Error && e.message.startsWith("XX001"),
  );
});

test("corrupt image is rejected with XX001", () => {
  const image = toImage(pkTableDB(), GOLDEN_PAGE_SIZE, 1n);
  image[0] ^= 0xff; // smash slot 0 magic
  image[GOLDEN_PAGE_SIZE] ^= 0xff; // smash slot 1 magic
  assert.throws(
    () => loadEngine(image, GOLDEN_ENV),
    (e: unknown) => e instanceof Error && e.message.startsWith("XX001"),
  );
});

// The `mood` enum-type entry body in enum_table.jed (format.md *Enum-type entry*): label_count u32 =
// 4, then each label (u8 length + UTF-8) with its sort key (u8 length + bytes), in sort-key order —
// sad 80, meh 80 80, ok 81, happy 82.
const MOOD_ENTRY = Uint8Array.from([
  0, 0, 0, 4, 3, 0x73, 0x61, 0x64, 1, 0x80, 3, 0x6d, 0x65, 0x68, 2, 0x80, 0x80, 2, 0x6f, 0x6b, 1,
  0x81, 5, 0x68, 0x61, 0x70, 0x70, 0x79, 1, 0x82,
]);

// enum_table.jed with `patch` applied to the bytes of its mood entry (offsets relative to
// MOOD_ENTRY) and the page checksum refreshed.
function patchedEnumImage(patch: [number, number][]): Uint8Array {
  const image = fixture("enum_table.jed");
  const at = findBytes(image, MOOD_ENTRY);
  assert.ok(at >= 0, "locate the mood enum entry");
  for (const [offset, byte] of patch) image[at + offset] = byte;
  refreshPageCrc(image, at);
  return image;
}

// A corrupt enum-type entry is XX001 at load (format.md *Enum-type entry*): sort keys not strictly
// ascending, a malformed sort key, a repeated label, and bytes after the last label.
test("enum entry corruption is rejected", () => {
  const cases: [string, [number, number][]][] = [
    ["unordered enum sort keys", [[21, 0x7f]]], // ok 81 → 7f, below meh's 80 80
    ["a malformed enum sort key", [[29, 0x01]]], // happy 82 → 01: never a last byte
    [
      "a repeated enum label",
      [
        [11, 0x73],
        [12, 0x61],
        [13, 0x64],
      ],
    ], // meh → sad
    ["trailing enum entry bytes", [[3, 3]]], // label_count 4 → 3
  ];
  for (const [what, patch] of cases) {
    assert.throws(
      () => loadEngine(patchedEnumImage(patch), GOLDEN_ENV),
      (e: unknown) => e instanceof Error && e.message.startsWith("XX001"),
      what,
    );
  }
  // The unpatched fixture still loads, so each rejection is the patch's doing.
  loadEngine(patchedEnumImage([]), GOLDEN_ENV);
});

// domain_table.jed with the bytes `find` (located once) patched at `patch` offsets relative to it,
// and the page checksum refreshed.
function patchedDomainImage(find: Uint8Array, patch: [number, number][]): Uint8Array {
  const image = fixture("domain_table.jed");
  const at = findBytes(image, find);
  assert.ok(at >= 0, "locate the patched bytes");
  for (const [offset, byte] of patch) image[at + offset] = byte;
  refreshPageCrc(image, at);
  return image;
}

const ascii = (s: string): number[] => [...s].map((c) => c.charCodeAt(0));
// The posint domain entry body (format.md *Domain entry*): base i32 (a v74 type reference: code 26,
// directory index 0, typmod −1), flags 0, one check posint_check (flags 0, text `value > 0`).
const POSINT_ENTRY = Uint8Array.from(
  ascii("\x1a\x00\x00\xff\xff\xff\xff\x00\x00\x01\x00\x0cposint_check\x00\x00\x09value > 0"),
);
// The small domain entry body's head: base domain posint (code 22), flags (not_null, default).
const SMALL_ENTRY_HEAD = Uint8Array.from(ascii("\x16\x00\x06posint\x03\x00\x0esmall_not_null"));
// Column id's entry: code 22, flags (not_null), the domain name small.
const ID_COLUMN = Uint8Array.from(ascii("\x02id\x16\x02\x00\x05small"));

// A corrupt domain entry, or a type code 22 that names no domain, is XX001 at load (format.md
// *Domain entry*, *Type reference*).
test("domain entry corruption is rejected", () => {
  const cases: [string, Uint8Array, [number, number][]][] = [
    ["a reserved domain flag", POSINT_ENTRY, [[7, 0x08]]],
    ["a reserved domain check flag", POSINT_ENTRY, [[24, 0x02]]],
    ["an unknown domain base type code", POSINT_ENTRY, [[0, 0x63]]],
    ["a retired domain base type code", POSINT_ENTRY, [[0, 0x02]]],
    ["a domain base reference past the directory", POSINT_ENTRY, [[1, 0x7f]]],
    [
      "a typmod on a type that takes none",
      POSINT_ENTRY,
      [
        [3, 0],
        [4, 0],
        [5, 0],
        [6, 0x05],
      ],
    ],
    ["a domain base naming no domain", SMALL_ENTRY_HEAD, [[8, 0x78]]],
    ["a column type code 22 naming no domain", ID_COLUMN, [[7, 0x78]]],
  ];
  for (const [what, find, patch] of cases) {
    assert.throws(
      () => loadEngine(patchedDomainImage(find, patch), GOLDEN_ENV),
      (e: unknown) => e instanceof Error && e.message.startsWith("XX001"),
      what,
    );
  }
  // The unpatched fixture still loads, so each rejection is the patch's doing.
  loadEngine(patchedDomainImage(POSINT_ENTRY, []), GOLDEN_ENV);
});

// The my_add(i64,i64) function entry body in function_table.jed (format.md *Function entry*): name,
// two unnamed i64 parameters (flags 0), result i64, returns byte 0, kernel int64_add, version 0.
const MY_ADD_ENTRY = Uint8Array.from(
  ascii(
    "\x00\x06my_add\x00\x02\x00\x00\x03i64\x00\x00\x03i64\x00\x03i64\x00\x00\x09int64_add\x00\x00\x00\x00",
  ),
);

// function_table.jed with `patch` applied to the my_add entry's bytes, the page checksum refreshed.
function patchedFunctionImage(patch: [number, number][]): Uint8Array {
  const image = fixture("function_table.jed");
  const at = findBytes(image, MY_ADD_ENTRY);
  for (const [offset, byte] of patch) image[at + offset] = byte;
  refreshPageCrc(image, at);
  return image;
}

// A corrupt function entry is XX001 at load: unknown flag bits, a body that ends early, a key that is
// not the definition's, or a type no catalog names.
test("function entry corruption is rejected", () => {
  const cases: [string, [number, number][]][] = [
    ["an unknown parameter flag", [[12, 0x08]]],
    ["a parameter name flag with no name", [[12, 0x02]]],
    ["a parameter count past the body", [[11, 0x09]]],
    ["a key that is not the definition's", [[4, 0x78]]],
    ["an unknown parameter type", [[15, 0x78]]],
  ];
  for (const [what, patch] of cases) {
    assert.throws(
      () => loadEngine(patchedFunctionImage(patch), GOLDEN_ENV),
      (e: unknown) => e instanceof Error && e.message.startsWith("XX001"),
      what,
    );
  }
  const e = loadEngine(patchedFunctionImage([]), GOLDEN_ENV);
  const got = rows(e, "SELECT my_add(1, 2), dbl(2), shout()").map((r) => r.map(render).join("|"));
  assert.deepEqual(got, ["3|3|XY"]);
});

// The labelled(i64) function entry body in set_function_table.jed (format.md *Function entry*):
// name, one unnamed i64 parameter, an empty result, returns byte 2 and the columns n i64 and label
// text, kernel jed.test/k.pairs, version 0.
const LABELLED_ENTRY = Uint8Array.from(
  ascii(
    "\x00\x08labelled\x00\x01\x00\x00\x03i64\x00\x00\x02\x00\x02\x00\x01n\x00\x03i64\x00\x05label\x00\x04text\x00\x10jed.test/k.pairs\x00\x00\x00\x00",
  ),
);

// The rn() function entry body in window_function_table.jed (format.md *Function entry*): name, no
// parameter, result i64, returns byte 3, kernel jed.test/k.rn, version 0.
const RN_ENTRY = Uint8Array.from(
  ascii("\x00\x02rn\x00\x00\x00\x03i64\x03\x00\x0djed.test/k.rn\x00\x00\x00\x00"),
);

// name's image with `patch` applied to entry's bytes, the page checksum refreshed.
function patchedEntryImage(name: string, entry: Uint8Array, patch: [number, number][]): Uint8Array {
  const image = fixture(name);
  const at = findBytes(image, entry);
  for (const [offset, byte] of patch) image[at + offset] = byte;
  refreshPageCrc(image, at);
  return image;
}

// A corrupt set function entry is XX001 at load: an unknown returns byte, a TABLE entry naming a
// result type or with no column, a column with an empty name. Offsets in LABELLED_ENTRY: the returns
// byte at 20, the column count at 21–22, the first column's name length at 23–24.
test("set function entry corruption is rejected", () => {
  const cases: [string, [number, number][]][] = [
    ["an unknown returns byte", [[20, 4]]],
    ["a value entry with no result type", [[20, 0]]],
    ["a TABLE entry with no column", [[22, 0]]],
    ["a TABLE column with an empty name", [[24, 0]]],
  ];
  for (const [what, patch] of cases) {
    assert.throws(
      () =>
        loadEngine(
          patchedEntryImage("set_function_table.jed", LABELLED_ENTRY, patch),
          SET_GOLDEN_ENV,
        ),
      (e: unknown) => e instanceof Error && e.message.startsWith("XX001"),
      what,
    );
  }
  const e = loadEngine(
    patchedEntryImage("set_function_table.jed", LABELLED_ENTRY, []),
    SET_GOLDEN_ENV,
  );
  const got = rows(
    e,
    "SELECT (SELECT sum(x) FROM nums(1, 4) AS x), (SELECT string_agg(label, ',') FROM labelled(2)), (SELECT sum(a + b) FROM recs(3) AS r(a i64, b i64))",
  ).map((r) => r.map(render).join("|"));
  assert.deepEqual(got, ["10|#,#|12"]);
});

// A file opens without a set definition's kernel; a call of it is XX002 when it runs, and the
// definition can be dropped.
test("a set function's kernel missing on reopen", () => {
  const e = loadEngine(fixture("set_function_table.jed"), GOLDEN_ENV);
  for (const sql of [
    "SELECT * FROM nums(1, 2)",
    "SELECT * FROM labelled(1)",
    "SELECT * FROM recs(1) AS r(a i64)",
  ]) {
    assert.throws(
      () => rows(e, sql),
      (err: unknown) => err instanceof Error && err.message.startsWith("XX002"),
      sql,
    );
  }
  run(e, "DROP FUNCTION labelled");
  assert.throws(
    () => rows(e, "SELECT * FROM labelled(1)"),
    (err: unknown) => err instanceof Error && err.message.startsWith("42883"),
  );
});

// A corrupt window function entry is XX001 at load: an unknown returns byte (offset 11 of RN_ENTRY).
// The unpatched file reads its definitions back and calls them.
test("window function entry corruption is rejected", () => {
  assert.throws(
    () =>
      loadEngine(
        patchedEntryImage("window_function_table.jed", RN_ENTRY, [[11, 4]]),
        WINDOW_GOLDEN_ENV,
      ),
    (e: unknown) => e instanceof Error && e.message.startsWith("XX001"),
  );
  const e = loadEngine(
    patchedEntryImage("window_function_table.jed", RN_ENTRY, []),
    WINDOW_GOLDEN_ENV,
  );
  run(e, "INSERT INTO t VALUES (2, 5), (3, 7)");
  const got = rows(
    e,
    "SELECT id, rn() OVER (ORDER BY id), prev(n) OVER (ORDER BY id), prev(n, 2) OVER (ORDER BY id) FROM t ORDER BY id",
  ).map((r) => r.map(render).join("|"));
  assert.deepEqual(got, ["1|1|NULL|NULL", "2|2|2|NULL", "3|3|5|2"]);
  const def = rows(e, "SELECT definition FROM jed_functions WHERE name = 'rn'").map((r) =>
    render(r[0]!),
  );
  assert.deepEqual(def, [
    "CREATE FUNCTION rn() RETURNS i64 LANGUAGE internal WINDOW AS 'jed.test/k.rn'",
  ]);
});

// A file opens without a window definition's kernel; a call of it is XX002 when it runs, a call
// without OVER is still 42809, and the definition can be dropped.
test("a window function's kernel missing on reopen", () => {
  const e = loadEngine(fixture("window_function_table.jed"), GOLDEN_ENV);
  const code = (sql: string): string => {
    try {
      rows(e, sql);
    } catch (err) {
      return err instanceof Error ? err.message.slice(0, 5) : String(err);
    }
    return "";
  };
  assert.equal(code("SELECT rn() OVER () FROM t"), "XX002");
  assert.equal(code("SELECT rn() FROM t"), "42809");
  run(e, "DROP FUNCTION rn");
  assert.equal(code("SELECT rn() OVER () FROM t"), "42883");
});

// The entries' bodies in operator_table.jed (format.md *Operator entry*, *Aggregate entry*, *Cast
// entry*).
// ###(i64,i64): symbol, left, right, function add8, commutator ###, no negator, restrict opaque.
const HASH_OPER_ENTRY = Uint8Array.from(
  ascii("\x00\x03###\x00\x03i64\x00\x03i64\x00\x04add8\x00\x03###\x00\x00\x00"),
);
// s2(i64): name, one argument i64, sfunc add8, stype i64, finalfunc neg8, flags 1, initcond "10".
const S2_AGG_ENTRY = Uint8Array.from(
  ascii("\x00\x02s2\x00\x01\x00\x03i64\x00\x04add8\x00\x03i64\x00\x04neg8\x01\x00\x00\x00\x0210"),
);
// s0(): name, no arguments, sfunc neg8, stype i64, no finalfunc, flags 1, initcond "1".
const S0_AGG_ENTRY = Uint8Array.from(
  ascii("\x00\x02s0\x00\x00\x00\x04neg8\x00\x03i64\x00\x00\x01\x00\x00\x00\x011"),
);
// s3(i64): name, one argument i64, sfunc add8, stype i64, no finalfunc, flags 2|4|8, the moving
// add8, sub8, i64, neg8, minitcond "0", combinefunc add8.
const S3_AGG_ENTRY = Uint8Array.from(
  ascii(
    "\x00\x02s3\x00\x01\x00\x03i64\x00\x04add8\x00\x03i64\x00\x00\x0e" +
      "\x00\x04add8\x00\x04sub8\x00\x03i64\x00\x04neg8\x00\x00\x00\x010\x00\x04add8",
  ),
);
// s4(i64 ORDER BY i64): name, two arguments i64 i64, sfunc add8, stype i64, finalfunc add8, flags
// 1|16|32 (initcond, ordered-set, hypothetical), initcond "0", one direct argument (format v81).
const S4_AGG_ENTRY = Uint8Array.from(
  ascii(
    "\x00\x02s4\x00\x02\x00\x03i64\x00\x03i64\x00\x04add8\x00\x03i64\x00\x04add8\x31\x00\x00\x00\x010\x00\x01",
  ),
);
// s5(cents): name, one argument cents, empty sfunc, stype and finalfunc, flags 128 (kernel), the
// kernel int64_sum (format v82).
const S5_AGG_ENTRY = Uint8Array.from(
  ascii("\x00\x02s5\x00\x01\x00\x05cents\x00\x00\x00\x00\x00\x00\x80\x00\x09int64_sum"),
);
// cents,i64: source, target, function cent_val, context assignment.
const CENTS_CAST_ENTRY = Uint8Array.from(ascii("\x00\x05cents\x00\x03i64\x00\x08cent_val\x01"));

test("definition entries are in operator_table.jed", () => {
  const image = fixture("operator_table.jed");
  for (const e of [
    HASH_OPER_ENTRY,
    S2_AGG_ENTRY,
    S0_AGG_ENTRY,
    S3_AGG_ENTRY,
    S4_AGG_ENTRY,
    S5_AGG_ENTRY,
    CENTS_CAST_ENTRY,
  ]) {
    findBytes(image, e);
  }
});

// operator_table.jed with `patch` applied to entry's bytes, the page checksum refreshed.
function patchedDefinitionImage(entry: Uint8Array, patch: [number, number][]): Uint8Array {
  const image = fixture("operator_table.jed");
  const at = findBytes(image, entry);
  for (const [offset, byte] of patch) image[at + offset] = byte;
  refreshPageCrc(image, at);
  return image;
}

// A corrupt operator, aggregate or cast entry is XX001 at load: an unknown selectivity class, flag
// bit or context, a body that ends early or runs past its fields, or a key that is not the
// definition's.
test("definition entry corruption is rejected", () => {
  const cases: [string, Uint8Array, [number, number][]][] = [
    ["an unknown selectivity class", HASH_OPER_ENTRY, [[28, 3]]],
    ["an operator key that is not the definition's", HASH_OPER_ENTRY, [[2, 0x40]]],
    ["an operator field past the body", HASH_OPER_ENTRY, [[27, 9]]],
    ["an unknown aggregate flag bit", S2_AGG_ENTRY, [[28, 3]]],
    ["an aggregate body past its fields", S2_AGG_ENTRY, [[28, 0]]],
    ["an aggregate key that is not the definition's", S2_AGG_ENTRY, [[3, 0x33]]],
    ["an unknown aggregate flag bit (v78)", S3_AGG_ENTRY, [[24, 0x1e]]],
    ["a moving initial condition without a moving implementation", S3_AGG_ENTRY, [[24, 0x0c]]],
    ["a moving field past the body", S3_AGG_ENTRY, [[26, 0x40]]],
    ["a combine function past the body", S3_AGG_ENTRY, [[54, 9]]],
    ["a star aggregate's key given an argument", S0_AGG_ENTRY, [[5, 1]]],
    ["the kernel flag beside another flag (v82)", S4_AGG_ENTRY, [[33, 0xb1]]],
    [
      "a hypothetical aggregate that is not ordered-set",
      S4_AGG_ENTRY,
      [
        [33, 0x21],
        [39, 0],
        [40, 0],
      ],
    ],
    ["an ordered-set aggregate without an aggregated argument", S4_AGG_ENTRY, [[40, 2]]],
    ["an ordered-set aggregate's fields past the body", S4_AGG_ENTRY, [[33, 0x10]]],
    ["a kernel aggregate with a transition function", S5_AGG_ENTRY, [[14, 1]]],
    ["a kernel aggregate with another flag", S5_AGG_ENTRY, [[19, 0x81]]],
    ["a kernel aggregate with an empty kernel", S5_AGG_ENTRY, [[21, 0]]],
    ["a kernel past the body", S5_AGG_ENTRY, [[21, 10]]],
    ["an unknown cast context", CENTS_CAST_ENTRY, [[22, 3]]],
    ["a cast key that is not the definition's", CENTS_CAST_ENTRY, [[9, 0x75]]],
  ];
  for (const [what, entry, patch] of cases) {
    assert.throws(
      () => loadEngine(patchedDefinitionImage(entry, patch), OPERATOR_ENV),
      (e: unknown) => e instanceof Error && e.message.startsWith("XX001"),
      what,
    );
  }
  const e = loadEngine(patchedDefinitionImage(HASH_OPER_ENTRY, []), OPERATOR_ENV);
  const got = rows(
    e,
    "SELECT 1 ### 2, !! 3, (SELECT s1(n) FROM t), (SELECT s2(n) FROM t), CAST('3'::cents AS i64), (SELECT s0(*) FROM t), (SELECT s3(n) FROM t), (SELECT s3(n) OVER (ROWS BETWEEN CURRENT ROW AND CURRENT ROW) FROM t), (SELECT s4(5) WITHIN GROUP (ORDER BY n) FROM t), s5('3'::cents)",
  ).map((r) => r.map(render).join("|"));
  assert.deepEqual(got, ["3|-3|2|-12|3|-1|2|-2|7|3"]);
});

// A file opens in an environment without a definition's function: the definition stays in the
// catalog (jed_casts lists it) and SQL finds no such cast; the operators and aggregates over its
// definitions still work.
test("definition without its function", () => {
  const e = loadEngine(fixture("operator_table.jed"), goldenBuilder(false).build());
  const got = rows(
    e,
    "SELECT 1 ### 2, (SELECT s2(n) FROM t), (SELECT count(*) FROM jed_casts)",
  ).map((r) => r.map(render).join("|"));
  assert.deepEqual(got, ["3|-12|1"]);
  assert.throws(
    () => rows(e, "SELECT CAST('3'::cents AS i64)"),
    (err: unknown) => err instanceof Error && err.message.startsWith("42846"),
  );
});

// A stored enum value whose sort key names no label of its type is XX001 when it is read
// (format.md *Value codec*, enum): happy's key moves from 82 to 83, a well-formed key no stored
// value has, so the rows that stored 82 now name nothing. The entry itself is valid, so the load
// succeeds.
test("enum value with unknown sort key is rejected", () => {
  const db = loadEngine(patchedEnumImage([[29, 0x83]]), GOLDEN_ENV);
  assert.throws(
    () => rows(db, "SELECT m, ms, note, d FROM t"),
    (e: unknown) => e instanceof Error && e.message.startsWith("XX001"),
  );
});

// bpchar_table.jed with the bytes at `pattern` replaced by `replacement` and the page checksum
// refreshed.
function patchedBpcharImage(pattern: number[], replacement: number[]): Uint8Array {
  assert.equal(pattern.length, replacement.length);
  const image = fixture("bpchar_table.jed");
  const at = findBytes(image, Uint8Array.from(pattern));
  image.set(replacement, at);
  refreshPageCrc(image, at);
  return image;
}

// A corrupt bpchar entry is XX001 (format.md v60, v74): a column or composite field whose type
// reference becomes the retired code 23 (bpchar's code before v74) or 25 (the retired host
// descriptor) fails the load, and a stored bpchar value that is not UTF-8 fails the read, as a text
// value does.
test("bpchar entry corruption is rejected", () => {
  const cases: [number[], number[], string][] = [
    [ascii("\x00\x01b\x1a"), ascii("\x00\x01b\x19"), "a column type code 25"],
    [ascii("\x00\x01b\x1a"), ascii("\x00\x01b\x17"), "a column type code 23"],
    [ascii("\x00\x01f\x1a"), ascii("\x00\x01f\x19"), "a field type code 25"],
  ];
  for (const [pattern, replacement, what] of cases) {
    assert.throws(
      () => loadEngine(patchedBpcharImage(pattern, replacement), GOLDEN_ENV),
      (e: unknown) => e instanceof Error && e.message.startsWith("XX001"),
      what,
    );
  }
  const db = loadEngine(patchedBpcharImage(ascii("free"), [0xff, ...ascii("ree")]), GOLDEN_ENV);
  assert.throws(
    () => rows(db, "SELECT b FROM t"),
    (e: unknown) => e instanceof Error && e.message.startsWith("XX001"),
    "a non-UTF-8 bpchar value",
  );
  // The unpatched fixture loads and reads, so each rejection is the patch's doing.
  rows(loadEngine(fixture("bpchar_table.jed"), GOLDEN_ENV), "SELECT b FROM t");
});

// A corrupt time entry is XX001 (format.md v66, v74): column a's reference code 26 becomes the
// retired 24 (time's code before v74), or its typmod 3 becomes 7, and fails the load; the unpatched
// fixture (the same pattern written back unchanged) loads.
test("time entry corruption is rejected", () => {
  // column `a time(3)`: name, code 26, flags 0, directory index 0, typmod 3.
  const a = ascii("\x00\x01a\x1a\x00\x00\x01\x00\x00\x00\x03");
  const patched = (replacement: number[]): Uint8Array => {
    const image = fixture("time_table.jed");
    const at = findBytes(image, Uint8Array.from(a));
    image.set(replacement, at);
    refreshPageCrc(image, at);
    return image;
  };
  for (const [replacement, what] of [
    [ascii("\x00\x01a\x18\x00\x00\x01\x00\x00\x00\x03"), "a column type code 24"],
    [ascii("\x00\x01a\x1a\x00\x00\x01\x00\x00\x00\x07"), "a time precision above 6"],
  ] as const) {
    assert.throws(
      () => loadEngine(patched(replacement), GOLDEN_ENV),
      (e: unknown) => e instanceof Error && e.message.startsWith("XX001"),
      what,
    );
  }
  // The unpatched fixture loads, so each rejection is the patch's doing.
  loadEngine(patched(a), GOLDEN_ENV);
});

// A partial GiST index that no exclusion names is legal from v65 (gist.md §5.1), but a partial index
// of any other non-btree kind stays XX001: gist_followon_table.jed's partial t_span_live with its index
// kind patched from GiST (2) to GIN (1) fails the load. The unpatched fixture loads and serves the
// partial read.
test("gist follow-on entry corruption is rejected", () => {
  // name t_span_live, one key (column 2), flags bit1 has_predicate, kind 2 (GiST). From v74 the
  // golden's table entry is long enough to be stored compressed, so the patch goes into the same
  // catalog written at a page size that keeps it inline.
  const ps = 4096;
  const pattern = [...ascii("t_span_live"), 0x00, 0x01, 0x00, 0x02, 0x02, 0x02];
  const image = toImage(gistFollowonTableDB(), ps, 1n);
  const at = findBytes(image, Uint8Array.from(pattern));
  image[at + pattern.length - 1] = 0x01;
  refreshPageCrc(image, at, ps);
  assert.throws(
    () => loadEngine(image, GOLDEN_ENV),
    (e: unknown) => e instanceof Error && e.message.startsWith("XX001"),
  );
  const db = loadEngine(fixture("gist_followon_table.jed"), GOLDEN_ENV);
  assert.deepEqual(rows(db, "SELECT id FROM t WHERE live AND span && int4range(2,6) ORDER BY id"), [
    [{ kind: "int", int: 1n }],
  ]);
});

// array_typmod_table.jed with the bytes at `pattern` (a unique run inside a catalog entry) replaced by
// `replacement` and the page checksum refreshed.
function patchedArrayTypmodImage(pattern: number[], replacement: number[]): Uint8Array {
  assert.equal(pattern.length, replacement.length);
  const image = fixture("array_typmod_table.jed");
  const at = findBytes(image, Uint8Array.from(pattern));
  image.set(replacement, at);
  refreshPageCrc(image, at);
  return image;
}

// An array element reference whose typmod is out of range, or a retired element code, is XX001 at
// load (format.md v59, v74 *Type reference*): a decimal precision above 1000 or an i16 scale outside
// ±1000 (v61), a timestamp precision above 6, an unknown interval qualifier, a precision on a
// qualifier without SECOND, a typmod below −1 — on a column, and on a composite's array field — and
// the retired scalar element codes.
test("array element typmod corruption is rejected", () => {
  // Column `n decimal(5,2)[]`: name, code 15, flags, element reference code 26, index 0, typmod
  // 5<<16|2.
  const n = ascii("\x00\x01n\x0f\x00\x1a\x00\x00\x00\x05\x00\x02");
  // Column `ts timestamp(2)[]`: element reference index 4, typmod 2.
  const ts = ascii("\x00\x02ts\x0f\x00\x1a\x00\x04\x00\x00\x00\x02");
  // Column `iv interval day to second(1)[]`: element reference index 2, typmod 10<<16|1.
  const iv = ascii("\x00\x02iv\x0f\x00\x1a\x00\x02\x00\x0a\x00\x01");
  const cases: [number[], number[], string][] = [
    [
      n,
      ascii("\x00\x01n\x0f\x00\x1a\x00\x00\x03\xe9\x00\x02"),
      "a decimal element precision above 1000",
    ],
    [
      n,
      ascii("\x00\x01n\x0f\x00\x1a\x00\x00\x00\x05\x03\xe9"),
      "a decimal element scale above 1000",
    ],
    [
      n,
      ascii("\x00\x01n\x0f\x00\x1a\x00\x00\x00\x05\xfc\x17"),
      "a decimal element scale below -1000",
    ],
    [n, ascii("\x00\x01n\x0f\x00\x1a\x00\x00\xff\xff\xff\xfe"), "a typmod below -1"],
    [n, ascii("\x00\x01n\x0f\x00\x06\x00\x00\x00\x05\x00\x02"), "a retired element type code 6"],
    [
      ts,
      ascii("\x00\x02ts\x0f\x00\x1a\x00\x04\x00\x00\x00\x07"),
      "a timestamp element precision above 6",
    ],
    [
      iv,
      ascii("\x00\x02iv\x0f\x00\x1a\x00\x02\x00\x0e\x00\x01"),
      "an unknown interval element qualifier",
    ],
    [
      iv,
      ascii("\x00\x02iv\x0f\x00\x1a\x00\x02\x00\x01\x00\x01"),
      "an interval element precision without SECOND",
    ],
    // Composite field `xs decimal(4,1)[]`: code 15, element reference index 0, typmod 4<<16|1, flags.
    [
      ascii("\x00\x02xs\x0f\x1a\x00\x00\x00\x04\x00\x01\x00"),
      ascii("\x00\x02xs\x0f\x1a\x00\x00\x00\x04\xfc\x17\x00"),
      "a composite array field's element scale below -1000",
    ],
  ];
  for (const [pattern, replacement, what] of cases) {
    assert.throws(
      () => loadEngine(patchedArrayTypmodImage(pattern, replacement), GOLDEN_ENV),
      (e: unknown) => e instanceof Error && e.message.startsWith("XX001"),
      what,
    );
  }
  // The unpatched fixture loads, so each rejection is the patch's doing.
  loadEngine(patchedArrayTypmodImage(n, n), GOLDEN_ENV);
});

// A type directory entry no reference uses is XX001 at load (format.md v74 *Type directory entry*;
// layout-classes.md §13.8 item 2). type_directory_table.jed's column `sc scaled` is the only reference
// to `scaled` (index 4: bpchar, decimal, i32, interval, scaled, …); pointing it at `i32` (index 2, which
// takes no typmod either) leaves the `scaled` entry unused.
test("a type directory entry no reference uses is rejected", () => {
  const image = fixture("type_directory_table.jed");
  const pattern = [0x00, 0x02, 0x73, 0x63, 0x1a, 0x00, 0x00, 0x04, 0xff, 0xff, 0xff, 0xff];
  const find = (from: number): number => {
    for (let i = from; i + pattern.length <= image.length; i++) {
      if (pattern.every((b, j) => image[i + j] === b)) return i;
    }
    return -1;
  };
  const at = find(0);
  assert.ok(at >= 0 && find(at + 1) < 0, "locate the one `sc` column reference");
  image[at + 7] = 0x02;
  refreshPageCrc(image, at, 1024);
  assert.throws(
    () => loadEngine(image, GOLDEN_ENV),
    (e: unknown) =>
      e instanceof Error && e.message.startsWith("XX001") && e.message.includes("scaled"),
  );
});
