package jed

// Golden-file cross-core test (CLAUDE.md §8). The load-bearing honesty test for the
// on-disk format: each core must (a) READ a checked-in golden into the expected
// catalog + rows, and (b) WRITE the same logical database to bytes equal to the
// golden EXACTLY. Because the format is deterministic, this gives
// rust-bytes == golden == go-bytes, so each core reads the other's output without any
// live cross-process exchange. Goldens are authored at page_size 256 by
// spec/fileformat/verify.rb (the independent reference).

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// goldenPageSize is the (small, reviewable) page size the goldens are authored at.
const goldenPageSize = 256

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	dir, _ := os.Getwd()
	for {
		p := filepath.Join(dir, "spec", "fileformat", "fixtures", name)
		if b, err := os.ReadFile(p); err == nil {
			return b
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("could not locate spec/fileformat/fixtures/%s", name)
		}
		dir = parent
	}
}

func run(t *testing.T, db dbHandle, sql string) {
	t.Helper()
	if _, err := queryOutcome(db, sql, nil); err != nil {
		t.Fatalf("%q: %v", sql, err)
	}
}

// pkTableDB is CREATE TABLE t (id i32 PRIMARY KEY, v i16) with 20 rows (id 3's v
// is NULL) — enough to span more than one data page at page_size 256.
func pkTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v i16)")
	for i := int64(1); i <= 20; i++ {
		v := fmt.Sprintf("%d", i*10)
		if i == 3 {
			v = "NULL"
		}
		run(t, db, fmt.Sprintf("INSERT INTO t VALUES (%d, %s)", i, v))
	}
	return db
}

func oneTableEmptyDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v i16)")
	return db
}

func rowCountTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY)")
	run(t, db, "INSERT INTO t VALUES (1), (2), (3)")
	return db
}

func statisticsTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE fresh (id i32 PRIMARY KEY, v text)")
	run(t, db, "CREATE TABLE stale (id i32 PRIMARY KEY, v text)")
	run(t, db, "INSERT INTO fresh VALUES (1, 'a'), (2, 'a'), (3, 'b'), (4, NULL)")
	run(t, db, "INSERT INTO stale VALUES (1, 'x'), (2, 'x'), (3, NULL)")
	run(t, db, "ANALYZE fresh")
	run(t, db, "ANALYZE stale")
	run(t, db, "INSERT INTO stale VALUES (4, 'y')")
	return db
}

// statisticsDecimalTableDB is statistics over a fixed-width numeric(6,2) column (format.md v51): the
// leaf holds 4-byte slots, the statistics entries the self-describing decimal codec. Must match
// verify.rb's STATISTICS_DECIMAL_TABLE.
func statisticsDecimalTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, amt numeric(6,2))")
	run(t, db, "INSERT INTO t VALUES (1, 1.50), (2, 1.50), (3, 2.25), (4, NULL)")
	run(t, db, "ANALYZE t")
	return db
}

// statisticsTermsTableDB is v42 GIN term statistics (statistics.md §4.5): `ANALYZE t (tags, doc)`
// over 105 rows whose tags truncate to the 100-term list and whose four documents give key and value
// terms. Must match verify.rb's STATISTICS_TERMS_TABLE.
func statisticsTermsTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, tags i32[], doc jsonb)")
	run(t, db, "INSERT INTO t SELECT g::i32, ARRAY[g::i32, 0::i32], CASE g "+
		`WHEN 1 THEN '{"a": 1, "b": [true, "x"]}'::jsonb WHEN 2 THEN '{"a": 2}'::jsonb `+
		`WHEN 3 THEN '[1, "a"]'::jsonb WHEN 4 THEN '"s"'::jsonb END `+
		"FROM generate_series(1, 105) AS g")
	run(t, db, "ANALYZE t (tags, doc)")
	return db
}

// compositePKTableDB has a COMPOSITE primary key (constraints.md §3) — the stored key is
// the concatenation of the members' encodings (4-byte i32 then 2-byte i16,
// encoding.md §2.3). Rows insert in ascending tuple order (the tree shape is
// order-sensitive), with a negative first component and first-component ties broken by
// the second.
func compositePKTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (a i32, b i16, v i16, PRIMARY KEY (a, b))")
	for _, abv := range [][3]int64{
		{-2, 5, 10},
		{1, 1, 20},
		{1, 2, 30},
		{1, 3, 40},
		{2, 0, 50},
		{2, 1, 60},
		{3, 7, 70},
		{3, 9, 80},
	} {
		run(t, db, fmt.Sprintf("INSERT INTO t VALUES (%d, %d, %d)", abv[0], abv[1], abv[2]))
	}
	return db
}

// checkTableDB has CHECK constraints (constraints.md §4) — exercises the v4 catalog check
// list: an auto-named single-column check, an explicitly-named multi-column check, and a
// check whose persisted text exercises the token rendering (string literal with a doubled
// quote, decimal literals, >=/<=), stored in name order
// (price_range < t_b_check < t_note_check).
func checkTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (a int PRIMARY KEY, b int CHECK (b > 0), price numeric(8,2), "+
		"CONSTRAINT price_range CHECK (price >= 0.50 AND price <= 9999.99), note text, "+
		"CHECK (note = 'ok' OR note = 'a''b'))")
	run(t, db, "INSERT INTO t VALUES (1, 5, 1.00, 'ok'), (2, NULL, 9999.99, 'a''b'), "+
		"(3, 100, 0.50, 'ok')")
	return db
}

// indexTableDB has SECONDARY INDEXES (v5 — spec/design/indexes.md): the catalog reshape +
// the index trees. The PK list order (b, a) differs from declaration order (the lifted
// composite-PK narrowing); i_u covers a nullable uuid column holding a NULL (the
// encoding.md §2.2 presence tag in stored index order — NULL last), and the unnamed index
// auto-names to t_a_b_idx. Index records have empty payloads (key only).
func indexTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (a i32, b i32, u uuid, PRIMARY KEY (b, a))")
	run(t, db, "CREATE INDEX i_u ON t (u)")
	run(t, db, "CREATE INDEX ON t (a, b)")
	run(t, db, "INSERT INTO t VALUES (1, 10, '550e8400-e29b-41d4-a716-446655440000'), "+
		"(2, 10, NULL), (3, 20, '00000000-0000-0000-0000-000000000000')")
	return db
}

// exprIndexTableDB has an EXPRESSION index key (v26 — the per-index 0xFFFF sentinel + canonical
// text, indexes.md §6): a plain column index t_email_idx beside the UNIQUE expression index
// t_lower_idx over lower(email). The table is EMPTY (both index trees empty, root 0), so the
// fixture isolates the v26 catalog change. Must match verify.rb's EXPR_INDEX_TABLE.
func exprIndexTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, email text)")
	run(t, db, "CREATE INDEX ON t (email)")
	run(t, db, "CREATE UNIQUE INDEX ON t (lower(email))")
	return db
}

// partialIndexTableDB has PARTIAL index predicates (v27 — the index_flags bit1 + the canonical
// predicate text after index_root_page, indexes.md §9): a plain partial index t_amt_idx and a
// UNIQUE partial index t_uact (both WHERE status = 'active') beside a non-partial t_status_idx
// (bit1 clear, byte-identical to v26). The table is EMPTY (all three trees empty, root 0). Must
// match verify.rb's PARTIAL_INDEX_TABLE.
func partialIndexTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, status text, amt i32)")
	run(t, db, "CREATE INDEX ON t (amt) WHERE status = 'active'")
	run(t, db, "CREATE UNIQUE INDEX t_uact ON t (amt) WHERE status = 'active'")
	run(t, db, "CREATE INDEX ON t (status)")
	return db
}

// orderedIndexTableDB is the v46 ordered-index-keys fixture (spec/design/indexes.md §11,
// encoding.md §2.16): DESC / NULLS FIRST / DESC NULLS LAST elements (index_flags bit4 + the option
// bytes, the ordered entry slots) beside a plain index. Must match verify.rb's ORDERED_INDEX_TABLE.
func orderedIndexTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v text, n i32, d decimal)")
	run(t, db, "CREATE INDEX t_v_desc ON t (v DESC)")
	run(t, db, "CREATE INDEX t_n_nf ON t (n NULLS FIRST)")
	run(t, db, "CREATE UNIQUE INDEX t_mix ON t (d DESC NULLS LAST, n)")
	run(t, db, "CREATE INDEX t_plain ON t (n)")
	run(t, db, "INSERT INTO t VALUES (1, 'b', 10, 1.5), (2, NULL, NULL, NULL), (3, 'a', 20, -2), (4, 'ab', NULL, 100)")
	return db
}

// hostfuncIndexTableDB has a HOST-FUNCTION index dependency (v31 — the index_flags bit2 + the
// persisted dependency list after index_root_page, extensibility.md §8.1): the index t_geo_idx is on
// geo_hash(a), a host scalar function (i64 -> i64), component "com.example/geo_hash" at semantic
// version 1. The table is EMPTY (the tree empty, root 0), so the fixture isolates the v31 catalog
// change. Must match verify.rb's HOSTFUNC_INDEX_TABLE.
func timezoneIndexTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, ts timestamptz)")
	run(t, db, "CREATE INDEX t_zone_idx ON t ((ts AT TIME ZONE 'US/Eastern'),(ts AT TIME ZONE 'America/New_York')) WHERE ts IS NOT NULL")
	return db
}

func hostfuncIndexTableDB(t *testing.T) *Session {
	env := envWith(t, geoHash("com.example/geo_hash", 1))
	db, err := CreateMemory(MemoryOptions{PageSize: goldenPageSize, Environment: env})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	s := mustSession(db, SessionOptions{})
	run(t, s, "CREATE TABLE t (id i64 PRIMARY KEY, a i64)")
	run(t, s, "CREATE INDEX t_geo_idx ON t (geo_hash(a))")
	return s
}

// hostfuncCheckTableDB has a HOST-FUNCTION check dependency (v35 — each check entry's check_flags byte
// + the dependency list, extensibility.md §7.1.3): t_a_check calls no host function (flags 0) and
// t_a_check1 calls geo_hash(a) (flags 1 + the list). EMPTY table, so the fixture isolates the v35
// catalog change. Must match verify.rb's HOSTFUNC_CHECK_TABLE.
func hostfuncCheckTableDB(t *testing.T) *Session {
	env := envWith(t, geoHash("com.example/geo_hash", 1))
	db, err := CreateMemory(MemoryOptions{PageSize: goldenPageSize, Environment: env})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	s := mustSession(db, SessionOptions{})
	run(t, s, "CREATE TABLE t (id i64 PRIMARY KEY, a i64 CHECK (a <> 0), CHECK (geo_hash(a) > 0))")
	return s
}

// hostfuncGeneratedTableDB pins v84 (builtin-registration.md §7 step 7a): a stored generated column
// calling the host function geo_hash records its dependency after the generation text (g), one without
// a host call writes the byte clear (h), and a domain check calling it records its list (small).
func hostfuncGeneratedTableDB(t *testing.T) *Session {
	env := envWith(t, geoHash("com.example/geo_hash", 1))
	db, err := CreateMemory(MemoryOptions{PageSize: goldenPageSize, Environment: env})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	s := mustSession(db, SessionOptions{})
	run(t, s, "CREATE DOMAIN small AS i64 CONSTRAINT small_check CHECK (geo_hash(VALUE) < 100)")
	run(t, s, "CREATE TABLE t (id i64 PRIMARY KEY, a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED, "+
		"h i64 GENERATED ALWAYS AS (a + 1) STORED, b small)")
	run(t, s, "INSERT INTO t (id, a, b) VALUES (1, 3, 4)")
	return s
}

// hostfuncGenericIndexTableDB pins v85 (builtin-registration.md §7 step 7b): generic host functions
// recorded by their slot spellings — code 27 for gen_hash's family:integer argument and same_as_input
// result, gen_first's anyarray argument and anyelement result, and gen_mix's family:integer argument
// beside its code-26 i64 argument and i64 result — each at component "com.example/gen", semantic
// version 1. Index t_gen_idx keys gen_hash(a) and gen_first(xs) (its list sorted by name: gen_first,
// then gen_hash), t_mix_idx gen_mix(a, id). EMPTY table, so the fixture isolates the v85 catalog
// change. Must match verify.rb's HOSTFUNC_GENERIC_INDEX_TABLE.
func hostfuncGenericIndexTableDB(t *testing.T) *Session {
	env := envWith(t, genHash(genComponent, 1), genFirst(genComponent, 1), genMix(1))
	db, err := CreateMemory(MemoryOptions{PageSize: goldenPageSize, Environment: env})
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	s := mustSession(db, SessionOptions{})
	run(t, s, "CREATE TABLE t (id i64 PRIMARY KEY, a i32, xs i64[])")
	run(t, s, "CREATE INDEX t_gen_idx ON t (gen_hash(a), gen_first(xs))")
	run(t, s, "CREATE INDEX t_mix_idx ON t (gen_mix(a, id))")
	return s
}

// uniqueTableDB has UNIQUE indexes (v6 — the per-index flags byte, indexes.md §8):
// t_v_key (a UNIQUE constraint's auto-name) over a nullable column holding two NULLs
// (NULLS DISTINCT — both stored), the named two-column constraint wv, a CREATE UNIQUE
// INDEX uq, and the plain index nu (flags 0 beside flags 1).
func uniqueTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v i32, w i32, "+
		"UNIQUE (v), CONSTRAINT wv UNIQUE (w, v))")
	run(t, db, "CREATE INDEX nu ON t (v)")
	run(t, db, "CREATE UNIQUE INDEX uq ON t (w)")
	run(t, db, "INSERT INTO t VALUES (1, 10, 100), (2, NULL, 200), (3, NULL, 300)")
	return db
}

// fkTableDB exercises FOREIGN KEY constraints (v11 — spec/design/constraints.md §6): a child
// table c with four FKs whose action bytes collectively pin every v30 action code and the v40
// match_full bit (c_x_y_fkey is MATCH FULL) — pinning the catalog foreign-key list (the name + local/ref ordinals + actions byte). Must match FK_TABLE
// (spec/fileformat/verify.rb).
func fkTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE p (pid i32 PRIMARY KEY, code i32 UNIQUE, a i32, b i32, UNIQUE (a, b))")
	run(t, db, "INSERT INTO p VALUES (1, 100, 10, 20), (2, 200, 30, 40)")
	run(t, db, "CREATE TABLE c (id i32 PRIMARY KEY, pid i32, pcode i32, x i32, y i32, mgr i32, "+
		"FOREIGN KEY (pid) REFERENCES p (pid) ON DELETE RESTRICT, "+
		"CONSTRAINT c_code_fk FOREIGN KEY (pcode) REFERENCES p (code) ON DELETE SET NULL, "+
		"FOREIGN KEY (x, y) REFERENCES p (a, b) MATCH FULL ON DELETE CASCADE ON UPDATE SET DEFAULT, "+
		"FOREIGN KEY (mgr) REFERENCES c (id))")
	run(t, db, "INSERT INTO c VALUES (10, 1, 100, 10, 20, NULL), (11, 2, 200, 30, 40, 10)")
	return db
}

// arrayTableDB has ARRAY (T[]) columns (v10 — spec/design/array.md): pins the catalog array-column
// entry (type_code 15 + the element-type descriptor, §3) and the compact value body (§4). An
// i32[] (fixed-width elements: no per-element length prefix) and a text[]; row 2 has an EMPTY
// array (ndim=0), row 3 a NULL element (the HAS_NULLS bitmap) and a whole-value NULL array (the
// lone 0x01 tag). Must match the Ruby reference's ARRAY_TABLE (spec/fileformat/verify.rb).
func arrayTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, xs i32[], tags text[])")
	run(t, db, "INSERT INTO t VALUES (1, ARRAY[10, 20, 30], ARRAY['a', 'b'])")
	run(t, db, "INSERT INTO t VALUES (2, '{40,50}', '{}')")
	run(t, db, "INSERT INTO t VALUES (3, ARRAY[1, NULL, 3], NULL)")
	// Row 4 pins the §12 shapes: a 2-D i32[] and a custom-lower-bound text[] (the lb i32 field).
	run(t, db, "INSERT INTO t VALUES (4, ARRAY[ARRAY[10,20],ARRAY[30,40]], '[2:3]={x,y}')")
	return db
}

// rangeTableDB is CREATE TABLE t (id i32 PRIMARY KEY, r i32range, br i64range) with rows exercising
// every range flags bit + the canonical-[) storage (spec/design/ranges.md §4): a finite [), an
// inclusive-upper literal that canonicalizes ([1,5] → [1,6)), the EMPTY range, infinite bounds
// (lower-only, both), a NULL range, an exclusive-lower literal with infinite upper ((5,) → [6,)), and
// a singleton ([1,1] → [1,2)). Pins range_table.jed cross-core.
func rangeTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, r i32range, br i64range)")
	run(t, db, "INSERT INTO t VALUES (1, '[1,5)', '[10,20)')")
	run(t, db, "INSERT INTO t VALUES (2, '[1,5]', NULL)")
	run(t, db, "INSERT INTO t VALUES (3, 'empty', '(,100)')")
	run(t, db, "INSERT INTO t VALUES (4, '(,)', '(5,)')")
	run(t, db, "INSERT INTO t VALUES (5, NULL, '[1,1]')")
	return db
}

// rangePKTableDB: an i32range PRIMARY KEY — the first CONTAINER key (encoding.md §2.11). The
// range-bounds key (empty/±∞/inclusivity framing around the i32 element key) lands in the key slot.
// Rows are inserted in ASCENDING range_total_cmp order to match verify.rb's ascending-key tree builder.
func rangePKTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (k i32range PRIMARY KEY, v i32)")
	run(t, db, "INSERT INTO t VALUES ('empty', 0)")
	run(t, db, "INSERT INTO t VALUES ('(,5)', 1)")
	run(t, db, "INSERT INTO t VALUES ('(,)', 2)")
	run(t, db, "INSERT INTO t VALUES ('[1,5)', 3)")
	run(t, db, "INSERT INTO t VALUES ('[2,4)', 4)")
	run(t, db, "INSERT INTO t VALUES ('[2,)', 5)")
	return db
}

// arrayPKTableDB: an i32[] PRIMARY KEY — the SECOND container key (encoding.md §2.14), the first
// whose key length varies with the element count. Rows are inserted in ASCENDING array_total_cmp
// order (empty, shorter-prefix, element-wise, NULL element last). Pins array_pk_table.jed cross-core.
func arrayPKTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE k (key i32[] PRIMARY KEY, v i32)")
	run(t, db, "INSERT INTO k VALUES ('{}', 40)")
	run(t, db, "INSERT INTO k VALUES ('{1,2}', 20)")
	run(t, db, "INSERT INTO k VALUES ('{1,2,3}', 10)")
	run(t, db, "INSERT INTO k VALUES ('{1,NULL}', 50)")
	run(t, db, "INSERT INTO k VALUES ('{2}', 60)")
	return db
}

// jsonTableDB has a json column (verbatim text body, type_code 18 — spec/design/json.md §4). The
// stored bytes are the input text exactly (whitespace/key-order preserved), so this pins the
// length-prefixed text-shaped json body. Pins json_table.jed cross-core.
func jsonTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, j json)")
	run(t, db, "INSERT INTO t VALUES (1, '{\"a\": 1}')")
	run(t, db, "INSERT INTO t VALUES (2, '[1, 2, 3]')")
	run(t, db, "INSERT INTO t VALUES (3, NULL)")
	return db
}

// jsonpathTableDB has jsonpath values (format v75, spec/design/jsonpath.md §1): a jsonpath column, a
// jsonpath[] column and a composite field of jsonpath, each stored as the path's canonical text exactly
// as a json value is. The inputs are not canonical ('$.a' is stored as $."a"), so this pins that the
// stored text is the compiler's rendering. Pins jsonpath_table.jed.
func jsonpathTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TYPE pathrow AS (label text, path jsonpath)")
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, p jsonpath, ps jsonpath[], r pathrow)")
	run(t, db, `INSERT INTO t VALUES (1, '$.a', '{"$.b","strict $.c[*]"}', ROW('x', '$ ? (@ > 1)'))`)
	run(t, db, "INSERT INTO t VALUES (2, NULL, '{}', NULL)")
	run(t, db, `INSERT INTO t VALUES (3, 'lax $.a.b[1 to last]', '{"$.x",NULL}', ROW('y', NULL))`)
	return db
}

// jsonbTableDB has a jsonb column (the canonical tagged-node tree, type_code 19 —
// spec/design/json.md §2). The rows exercise every node tag: an object (ntagObject) with a number
// (ntagNumber), a nested array (ntagArray) of a boolean (ntagTrue) and JSON null (ntagNull); a bare
// string (ntagString); a bare number; and a SQL NULL. Pins jsonb_table.jed.
func jsonbTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, j jsonb)")
	run(t, db, "INSERT INTO t VALUES (1, '{\"a\": 1, \"b\": [true, null]}')")
	run(t, db, "INSERT INTO t VALUES (2, '\"hello\"')")
	run(t, db, "INSERT INTO t VALUES (3, '42')")
	run(t, db, "INSERT INTO t VALUES (4, NULL)")
	return db
}

// ginArrayTableDB has a GIN inverted index (v13 — the per-index index_kind byte, spec/design/gin.md):
// i_nums_gin over an i32[] column (kind 1) beside an ordinary ordered index i_n over a scalar
// column (kind 0 — a btree index cannot sit on the array column). Rows exercise term dedup (row 2's
// duplicate 20), an empty and a NULL whole-value array (rows 3/4 → no entries), and a NULL element
// (row 5). Rows are inserted before the indexes so each builds via the sorted-bulk path, matching
// the Ruby reference's GIN_ARRAY_TABLE.
func ginArrayTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, nums i32[], n i32)")
	run(t, db, "INSERT INTO t VALUES (1, '{10,20,30}', 1), (2, '{20,20,40}', 2), (3, '{}', 3), (4, NULL, 4), (5, '{10,NULL,50}', 5)")
	run(t, db, "CREATE INDEX i_n ON t (n)")
	run(t, db, "CREATE INDEX i_nums_gin ON t USING gin (nums)")
	return db
}

// ginGapTableDB pins both the v93 gap bodies and the term + maximum
// separators promoted from the 256-byte leaves.
func ginGapTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id bigint PRIMARY KEY, tags bigint[])")
	run(t, db, "INSERT INTO t SELECT g, ARRAY[0::bigint, g % 32] FROM generate_series(1,128) g")
	run(t, db, "CREATE INDEX i_tags_gin ON t USING gin (tags)")
	return db
}

// gistRangeTableDB has a GiST index over an i32range column (kind 2, v20 — spec/design/gist.md
// GX1): pins the index_kind = 2 byte and the persisted R-tree (page types 5/6). 6 bounded [) ranges
// + one empty range and 90 more rows take several levels. Row
// 8's NULL range is not indexed. Mirrors the Ruby reference GIST_RANGE_TABLE.
func gistRangeTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, r i32range)")
	run(t, db, "INSERT INTO t VALUES (1, '[1,5)'), (2, '[10,20)'), (3, '[3,8)'), (4, '[100,200)'), "+
		"(5, '[50,60)'), (6, '[15,25)'), (7, 'empty'), (8, NULL)")
	run(t, db, "INSERT INTO t SELECT g::i32, i32range(g::i32 * 10, g::i32 * 10 + 5) FROM generate_series(101, 190) g")
	run(t, db, "CREATE INDEX t_r_gist ON t USING gist (r)")
	return db
}

// gistScalarTableDB has a GiST index over a SCALAR i32 column — the scalar `=` opclass (kind 2, v20
// — spec/design/gist.md GX2): pins the scalar bounding-key bytes ([min,max] over the
// order-preserving key encoding, distinguished from a range bound by the column's catalog type). 8
// rows with duplicate room numbers and 90 more rows take several levels. Row 9's NULL is not
// indexed. Mirrors the Ruby reference GIST_SCALAR_TABLE.
func gistScalarTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, room i32)")
	run(t, db, "INSERT INTO t VALUES (1, 10), (2, 20), (3, 10), (4, 30), (5, 20), (6, 40), (7, 10), "+
		"(8, 50), (9, NULL)")
	run(t, db, "INSERT INTO t SELECT g::i32, (g % 5)::i32 * 10 FROM generate_series(101, 190) g")
	run(t, db, "CREATE INDEX t_room_gist ON t USING gist (room)")
	return db
}

// Two v90 expression keys with a plain key between them and a partial predicate.
func gistExpressionTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, lo i32, hi i32)")
	run(t, db, "INSERT INTO t VALUES (1,9,1), (2,10,17), (3,3,5), (4,1,8), (5,6,8), (6,11,14)")
	run(t, db, "CREATE INDEX t_g ON t USING gist ((hi - lo), id, i32range(lo, hi)) WHERE id > 1")
	return db
}

// gistExcludeTableDB has an EXCLUDE constraint (v21 — spec/design/gist.md §7/§8, GX3): pins the
// per-table exclusion catalog list (name + backing index name + the (column, operator) element
// vector) AND a MULTI-COLUMN GiST index whose leaf bound is a scalar [min,max] room component
// concatenated with a range during component. 7 indexed rows fill it with a bulk build and 90 more
// edit it row by row. Row 8's NULL room is exempt (not indexed). Mirrors the Ruby reference
// GIST_EXCLUDE_TABLE.
func gistExcludeTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE booking (id i32 PRIMARY KEY, room i32, during i32range, "+
		"EXCLUDE USING gist (room WITH =, during WITH &&))")
	run(t, db, "INSERT INTO booking VALUES (1, 101, '[10,20)'), (2, 101, '[20,30)'), "+
		"(3, 102, '[10,20)'), (4, 102, '[30,40)'), (5, 103, '[10,20)'), "+
		"(6, 104, '[50,60)'), (7, 105, '[1,5)'), (8, NULL, '[10,20)')")
	run(t, db, "INSERT INTO booking SELECT g::i32, 100 + (g * 7 % 4)::i32, i32range((g * 37 % 90)::i32 * 10 + 100, "+
		"(g * 37 % 90)::i32 * 10 + 105) FROM generate_series(101, 190) g")
	return db
}

// excludeFollowonTableDB is the v45 exclusion follow-ons golden (spec/design/gist.md §7.1/§7.2): an
// EXCLUDE USING btree whose backing index is an ordered, non-unique two-column B-tree, beside a
// partial EXCLUDE USING gist … WHERE (b > 0) whose GiST index carries the predicate and holds only
// rows 1 and 4. Mirrors the Ruby reference's EXCLUDE_FOLLOWON_TABLE.
func excludeFollowonTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, c text, span i32range, b i32, "+
		"EXCLUDE USING btree (a WITH =, c WITH =), "+
		"EXCLUDE USING gist (span WITH &&) WHERE (b > 0))")
	run(t, db, "INSERT INTO t VALUES (1, 1, 'x', '[1,5)', 1), (2, 1, 'y', '[1,5)', 0), "+
		"(3, 2, 'x', '[3,8)', NULL), (4, NULL, 'x', '[10,20)', 2), (5, 1, NULL, '[2,4)', -1)")
	return db
}

// gistFollowonTableDB is the v65 GiST follow-ons golden (spec/design/gist.md §5.1): a standalone
// partial GiST index over a range column beside a plain scalar GiST index (Ruby GIST_FOLLOWON_TABLE).
func gistFollowonTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, room i32, span i32range, live boolean)")
	run(t, db, "INSERT INTO t VALUES (1, 7, '[1,5)', true), (2, 7, '[3,8)', false), "+
		"(3, NULL, '[10,20)', true), (4, 9, NULL, true), (5, 9, '[2,4)', NULL)")
	run(t, db, "CREATE INDEX t_room_gist ON t USING gist (room)")
	run(t, db, "CREATE INDEX t_span_live ON t USING gist (span) WHERE live")
	return db
}

// ginUuidTableDB has a GIN index over a uuid[] column (kind 1) — the non-integer GIN element-type
// golden (spec/design/gin.md §3/§4): each GIN term is the element's 16-byte uuid-raw16 key encoding,
// so entries are encode_uuid(term) ‖ storage_key (empty payload). Rows mirror ginArrayTableDB: term
// dedup (row 2's duplicate bb), an empty and a NULL whole-value array (rows 3/4 → no entries), and a
// NULL element (row 5). An ordinary ordered index i_n sits beside it (kind 0).
func ginUuidTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, tags uuid[], n i32)")
	run(t, db, "INSERT INTO t VALUES "+
		"(1, '{00000000-0000-0000-0000-0000000000aa,00000000-0000-0000-0000-0000000000bb,00000000-0000-0000-0000-0000000000cc}', 1), "+
		"(2, '{00000000-0000-0000-0000-0000000000bb,00000000-0000-0000-0000-0000000000bb,00000000-0000-0000-0000-0000000000dd}', 2), "+
		"(3, '{}', 3), "+
		"(4, NULL, 4), "+
		"(5, '{00000000-0000-0000-0000-0000000000aa,NULL,00000000-0000-0000-0000-0000000000ee}', 5)")
	run(t, db, "CREATE INDEX i_n ON t (n)")
	run(t, db, "CREATE INDEX i_tags_gin ON t USING gin (tags)")
	return db
}

// ginFloatTableDB has gIN indexes over f64[] and f32[] columns (kind 1) — the float GIN element golden
// (spec/design/gin.md §2/§4): each GIN term is the element's canonicalizing float-order-preserving
// key (encoding.md §2.8), so -0 and +0 share a term (row 1's tags) and every NaN is ONE term (row
// 2), while the stored values keep -0's sign bit. Rows 3/4 hold an empty and a NULL whole-value
// array (no entries) and row 5 NULL elements + a duplicate. An ordered index i_n sits beside them.
func ginFloatTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, tags f64[], r f32[], n i32)")
	run(t, db, "INSERT INTO t VALUES "+
		"(1, '{1.5,-0,0}', '{-0,0.5}', 1), (2, '{NaN,Infinity,NaN}', '{NaN}', 2), "+
		"(3, '{}', NULL, 3), (4, NULL, '{}', 4), "+
		"(5, '{-Infinity,NULL,-2.5}', '{100.25,NULL,100.25}', 5)")
	run(t, db, "CREATE INDEX i_n ON t (n)")
	run(t, db, "CREATE INDEX i_tags_gin ON t USING gin (tags)")
	run(t, db, "CREATE INDEX i_r_gin ON t USING gin (r)")
	return db
}

// ginIntervalTableDB has a GIN index over an interval[] column (kind 1) — the interval GIN element
// golden (spec/design/gin.md §2/§4): each GIN term is the element's 16-byte interval-span-i128 key
// (encoding.md §2.10), so row 1's span-equal 1 mon / 30 days / 720:00:00 are ONE term and row 2's
// duplicate -1 day one more, while the stored values keep their own fields. Rows 3/4 hold an empty
// and a NULL whole-value array (no entries) and row 5 a NULL element. An ordered index i_n sits
// beside it.
func ginIntervalTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v interval[], n i32)")
	run(t, db, "INSERT INTO t VALUES "+
		"(1, '{1 mon,30 days,720:00:00}', 1), (2, '{-1 day,1 sec,-1 day}', 2), (3, '{}', 3), "+
		"(4, NULL, 4), (5, '{100 years,NULL,-1 mon}', 5)")
	run(t, db, "CREATE INDEX i_n ON t (n)")
	run(t, db, "CREATE INDEX i_v_gin ON t USING gin (v)")
	return db
}

// ginTextTableDB is the text GIN element golden (gin.md §4.2): each term is the element's C text key;
// a duplicate, the empty string, a two-byte character, NULL elements, and empty / NULL arrays. An
// ordered index i_n sits beside it. Must match verify.rb's GIN_TEXT_TABLE.
func ginTextTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, tags text[], n i32)")
	run(t, db, "INSERT INTO t VALUES (1, '{red,blue,red}', 1), (2, '{\"\",é,NULL}', 2), (3, '{}', 3), "+
		"(4, NULL, 4), (5, '{\"a b\",red}', 5)")
	run(t, db, "CREATE INDEX i_n ON t (n)")
	run(t, db, "CREATE INDEX i_tags_gin ON t USING gin (tags)")
	return db
}

// ginDecimalByteaTableDB is the decimal / bytea GIN element golden (gin.md §4.3): 1.5 and 1.50 are
// one decimal term, a duplicate bytea one entry, an embedded 0x00 and the empty bytea are terms, NULL
// elements and empty / NULL arrays have none. An ordered index i_n sits beside them. Must match
// verify.rb's GIN_DECIMAL_BYTEA_TABLE.
func ginDecimalByteaTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, d decimal[], b bytea[], n i32)")
	run(t, db, "INSERT INTO t VALUES (1, '{1.5,2,1.50}', ARRAY['\\x61'::bytea, '\\x61'::bytea], 1), "+
		"(2, '{-7,0.00,NULL}', ARRAY['\\x00ff'::bytea, '\\x'::bytea, NULL], 2), "+
		"(3, '{}', '{}', 3), (4, NULL, NULL, 4), (5, '{100,1.5}', ARRAY['\\x0000'::bytea], 5)")
	run(t, db, "CREATE INDEX i_n ON t (n)")
	run(t, db, "CREATE INDEX i_d_gin ON t USING gin (d)")
	run(t, db, "CREATE INDEX i_b_gin ON t USING gin (b)")
	return db
}

// ginMultiTableDB is the v47 multi-column GIN golden (gin.md §4.4): every entry is column_tag ‖ term
// ‖ storage key over an i32[] and a jsonb column; NULL and empty values contribute nothing. Mirrors
// verify.rb's GIN_MULTI_TABLE.
func ginMultiTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, nums i32[], doc jsonb)")
	run(t, db, `INSERT INTO t VALUES (1, '{1,2}', '{"a": 1}'), (2, '{2,2}', NULL), (3, NULL, '["x"]'), (4, '{}', '{}')`)
	run(t, db, "CREATE INDEX i_multi_gin ON t USING gin (nums, doc)")
	return db
}

// ginJsonbTableDB is the jsonb_ops GIN golden (gin.md §2.1/§4.1): keys at two levels, an array
// string element (a KEY term) beside a member string value, every scalar kind, 1.5/1.50 as one number
// term, a duplicate term, a top-level string, {}, a SQL NULL, and a negative number. Must match
// verify.rb's GIN_JSONB_TABLE.
func ginJsonbTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, doc jsonb, n i32)")
	run(t, db, "CREATE INDEX i_n ON t (n)")
	run(t, db, "CREATE INDEX i_doc_gin ON t USING gin (doc)")
	run(t, db, "INSERT INTO t VALUES "+
		`(1, '{"a": 1, "b": [true, null, "x"], "c": {"d": "e"}}', 1), `+
		`(2, '["x", 1.5, 1.50, false, {"a": 2}]', 2), (3, '"x"', 3), (4, '{}', 4), (5, NULL, 5), `+
		`(6, '-0.001', 6)`)
	return db
}

// nopkTableDB has no primary key — exercises the stored synthetic i64 rowid key.
func nopkTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE r (a i16, b i64)")
	for _, ab := range [][2]int64{{7, 70}, {8, 80}, {9, 90}} {
		run(t, db, fmt.Sprintf("INSERT INTO r VALUES (%d, %d)", ab[0], ab[1]))
	}
	return db
}

// maxSepTableDB is the degenerate interior fan-out fixture (format.md "Interior node" / "Fan-out";
// bplus-reshape.md §4.2): a secondary index over near-RECORD_MAX(0) text keys — each 112-byte
// entry key packs two per index leaf, and two separators overflow an interior page, so the second
// leaf split takes the pinned N = 2 → m = 1 interior split and leaves a legal N = 0 interior on
// disk. The table rows externalize their (incompressible filler64) text. Must match verify.rb's
// MAX_SEP_TABLE.
func maxSepTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE m (id i32 PRIMARY KEY, s text)")
	run(t, db, "CREATE INDEX i_s ON m (s)")
	tail := fillerText(104)
	for i := 0; i < 6; i++ {
		s := string(rune('A'+i)) + tail
		run(t, db, fmt.Sprintf("INSERT INTO m VALUES (%d, '%s')", i+1, s))
	}
	return db
}

// tallTreeDB's wide text padding forces a HEIGHT-2 tree (an interior node whose children are
// themselves interior nodes) at page_size 256 — exercises interior-of-interior child pointers and
// post-order page allocation across a deeper tree (spec/fileformat/format.md).
func tallTreeDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, pad text)")
	for i := int64(1); i <= 18; i++ {
		run(t, db, fmt.Sprintf("INSERT INTO t VALUES (%d, 'row-%02d-%s')", i, i, strings.Repeat("x", 48)))
	}
	return db
}

// textTableDB has a text column — exercises the value codec's text branch (u16 length +
// UTF-8 bytes): the empty string, an embedded quote, a 2-byte char (é), a NULL text value,
// and a 4-byte astral char (😀). The PK stays i32 (no text key this slice).
func textTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, s text)")
	run(t, db, "INSERT INTO t VALUES (1, 'alice')")
	run(t, db, "INSERT INTO t VALUES (2, '')")
	run(t, db, "INSERT INTO t VALUES (3, 'O''Brien')")
	run(t, db, "INSERT INTO t VALUES (4, 'café')")
	run(t, db, "INSERT INTO t VALUES (5, NULL)")
	run(t, db, "INSERT INTO t VALUES (6, '😀')")
	return db
}

// varcharTableDB has a bounded varchar(5) column beside an unbounded text column — the v22
// text-column u32 varchar_max_len typmod slot (spec/design/types.md §15). Stored values are within
// the limit (a too-long value never reaches a golden). Must match verify.rb's VARCHAR_TABLE.
func varcharTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, code varchar(5), note text)")
	run(t, db, "INSERT INTO t VALUES (1, 'alice', 'hi')")
	run(t, db, "INSERT INTO t VALUES (2, 'ab', NULL)")
	run(t, db, "INSERT INTO t VALUES (3, '', 'long note text')")
	return db
}

// boolTableDB has a boolean column — exercises the value codec's boolean branch (a single
// bool-byte, 0x00 false / 0x01 true) plus a NULL boolean. The PK stays i32 (the boolean
// PRIMARY KEY case is boolPKTableDB).
func boolTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, flag boolean)")
	run(t, db, "INSERT INTO t VALUES (1, TRUE)")
	run(t, db, "INSERT INTO t VALUES (2, FALSE)")
	run(t, db, "INSERT INTO t VALUES (3, NULL)")
	return db
}

// boolPKTableDB has a boolean PRIMARY KEY (the second golden with a NON-integer stored key,
// after uuid) — the bool-byte key encoding (bare 1 byte 0x00 false / 0x01 true, no presence
// tag since a PK is NOT NULL, spec/design/encoding.md §2.9), plus a nullable boolean value
// column. Rows go in via INSERT and the store sorts them into key (byte) order: false (0x00)
// then true (0x01). Must match spec/fileformat/verify.rb's BOOL_PK_TABLE.
func boolPKTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (k boolean PRIMARY KEY, v boolean)")
	run(t, db, "INSERT INTO t VALUES (FALSE, TRUE)")
	run(t, db, "INSERT INTO t VALUES (TRUE, NULL)")
	return db
}

// textPKTableDB is the first golden with a VARIABLE-WIDTH non-integer stored key — the
// text-terminated-escape encoding (encoding.md §2.4). The store sorts rows into key (code-point /
// byte) order: "" < "Zeta"(0x5A) < "apple"(0x61) < "banana"(0x62) < "é"(0xC3). Must match
// spec/fileformat/verify.rb's TEXT_PK_TABLE.
func textPKTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (k text PRIMARY KEY, v i32)")
	run(t, db, "INSERT INTO t VALUES ('', 4)")
	run(t, db, "INSERT INTO t VALUES ('Zeta', NULL)")
	run(t, db, "INSERT INTO t VALUES ('apple', 2)")
	run(t, db, "INSERT INTO t VALUES ('banana', 3)")
	run(t, db, "INSERT INTO t VALUES ('é', 5)")
	return db
}

// byteaPKTableDB is the bytea-terminated-escape key encoding (encoding.md §2.6) — like text but
// over raw bytes, so the embedded-0x00 escape is exercised. The store sorts into unsigned-byte
// (key) order: ” < \x00 < \x61 < \x6100ff62 < \x6161 < \x62. Must match BYTEA_PK_TABLE.
func byteaPKTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (k bytea PRIMARY KEY, v i32)")
	run(t, db, `INSERT INTO t VALUES ('\x', 5)`)
	run(t, db, `INSERT INTO t VALUES ('\x00', 6)`)
	run(t, db, `INSERT INTO t VALUES ('\x61', 1)`)
	run(t, db, `INSERT INTO t VALUES ('\x6100ff62', 4)`)
	run(t, db, `INSERT INTO t VALUES ('\x6161', 2)`)
	run(t, db, `INSERT INTO t VALUES ('\x62', 3)`)
	return db
}

// decimalPKTableDB is the first golden with a VARIABLE-WIDTH SIGNED stored key — the
// decimal-order-preserving encoding (encoding.md §2.5). The store sorts into numeric (= key)
// order: -2.5 < -0.5 < 0 < 0.25 < 1.5 < 10 < 100.50; "100.50" stores scale 2 in its value body
// but normalizes in the key. Must match spec/fileformat/verify.rb's DECIMAL_PK_TABLE.
func decimalPKTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (k decimal PRIMARY KEY, v i32)")
	run(t, db, "INSERT INTO t VALUES (-2.5, 6)")
	run(t, db, "INSERT INTO t VALUES (-0.5, 5)")
	run(t, db, "INSERT INTO t VALUES (0, 4)")
	run(t, db, "INSERT INTO t VALUES (0.25, 1)")
	run(t, db, "INSERT INTO t VALUES (1.5, 2)")
	run(t, db, "INSERT INTO t VALUES (10, 3)")
	run(t, db, "INSERT INTO t VALUES (100.50, 7)")
	return db
}

// decimalTableDB has a decimal column — exercises the value codec's decimal branch (flags +
// u16 scale + u16 ndigits + base-10^4 groups) and the catalog typmod: an unconstrained numeric
// column `d` and a constrained numeric(10,2) column `m` (whose values are already at scale 2,
// so storing them is a no-op coercion). Covers positive, negative, zero, a multi-group
// coefficient, and a NULL. The PK stays i32 (no decimal key this slice).
func decimalTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, d numeric, m numeric(10,2))")
	run(t, db, "INSERT INTO t VALUES (1, 1.50, 1.50), (2, -12345.6789, -12.34), "+
		"(3, 0.00, 0.00), (4, 100000000.000001, 100.00), (5, NULL, NULL)")
	return db
}

// decimalFixedTableDB is fixed-width stored numeric(p,s) (format.md v51): a 2-byte numeric(4,2), a
// 4-byte numeric(9,0), and an 8-byte numeric(18,6) slot column beside a numeric(19,2) column, which
// keeps the variable-width codec. Each column's extremes, zero, a NULL, and a second leaf.
func decimalFixedTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, a numeric(4,2), b numeric(9,0), c numeric(18,6), "+
		"w numeric(19,2))")
	run(t, db, "INSERT INTO t VALUES "+
		"(1, 99.99, 999999999, 999999999999.999999, 99999999999999999.99), "+
		"(2, -99.99, -999999999, -999999999999.999999, -99999999999999999.99), "+
		"(3, 0.00, 0, 0.000000, 0.00), (4, 0.01, 1, 0.000001, 0.01), "+
		"(5, NULL, NULL, NULL, NULL), (6, -0.50, -42, -1.500000, NULL)")
	for i := 7; i <= 18; i++ {
		run(t, db, fmt.Sprintf("INSERT INTO t VALUES (%d, %d.25, %d, %d.000%03d, %d.00)", i, i, i*1000, i*7, i, i))
	}
	return db
}

// compactLeafTableDB exercises every v52 leaf form (format.md "Leaf node"). Table t: a fixed-key
// tree whose two leading primary-key columns are elided, a long shared key prefix, a dictionary
// column (status), base-plus-offsets over a fixed-width numeric slot and a timestamp, packed integer
// arrays (with NULLs and empty arrays), a mostly-NULL text column, and an index over status. Table u:
// variable-length text keys with a shared prefix and a key directory, a column of one value (offset
// width 0), and all-NULL columns. Rows are inserted in key order, one statement each.
func compactLeafTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (tenant i32, id i64, status text, amount numeric(10,2), ts timestamp, "+
		"tags i32[], note text, PRIMARY KEY (tenant, id))")
	run(t, db, "CREATE INDEX t_status_idx ON t (status)")
	statuses := []string{"open", "closed", "void"}
	for i := 0; i < 60; i++ {
		tags := fmt.Sprintf("ARRAY[%d, %d]", i%5, i%7)
		switch i % 10 {
		case 0:
			tags = "NULL"
		case 1:
			tags = "'{}'"
		}
		note := "NULL"
		if i%20 == 3 {
			note = "'n'"
		}
		run(t, db, fmt.Sprintf("INSERT INTO t VALUES (7, %d, '%s', %d.%02d, '2024-01-01 %02d:%02d:00', %s, %s)",
			1000+i, statuses[i%3], 100+i, i, i/60, i%60, tags, note))
	}
	run(t, db, "CREATE TABLE u (name text PRIMARY KEY, n i16, flag boolean, z i32)")
	for i := 0; i < 30; i++ {
		run(t, db, fmt.Sprintf("INSERT INTO u VALUES ('user/alpha/%02d', 5, NULL, NULL)", i))
	}
	return db
}

// goldenPageSizeOf is a plaintext golden's page size: goldenPageSize but for multiway_split.jed, whose
// edited leaves must hold 32 values stored whole beside enough rows (spec/fileformat/verify.rb).
// decimal_wide_table.jed's 16-byte slots and 39-digit decimals make rows wider than a 256-byte page
// admits.
func goldenPageSizeOf(name string) uint32 {
	switch name {
	case "multiway_split.jed":
		return 512
	case "decimal_wide_table.jed":
		return 1024
	}
	return goldenPageSize
}

// multiwaySplitDB is a tree shaped by single-row edits that take the multi-way leaf split
// (format.md "Multi-way split"), at page size 512. Table a: dense leaves whose v and x columns store
// no offsets, each edited leaf holding 16 distant v values before the edited row and 16 distant x
// values after it (each stored whole, region kind 6, which keeps up to 16); one replaced row and one
// inserted row take distant values in both columns, so a half holding either of them and either
// group holds 17, which no region stores whole, no two-way split fits, and each leaf splits in three.
// Table b: keys outside a shared prefix land at a leaf's edge and split two-way.
func multiwaySplitDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(512, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE a (id i32 PRIMARY KEY, v i64, x i64)")
	const far = 4000000000000
	distant := func(i int) [2]int64 {
		switch {
		case i >= 2 && i <= 17:
			return [2]int64{far, 7}
		case i >= 90 && i <= 105:
			return [2]int64{7, far}
		case i >= 115 && i <= 130:
			return [2]int64{-far, 7}
		case i >= 175 && i <= 190:
			return [2]int64{7, -far}
		}
		return [2]int64{7, 7}
	}
	for i := 1; i <= 600; i++ {
		if i != 160 {
			vx := distant(i)
			run(t, db, fmt.Sprintf("INSERT INTO a VALUES (%d, %d, %d)", i, vx[0], vx[1]))
		}
	}
	run(t, db, "UPDATE a SET v = 8000000000000, x = 8000000000000 WHERE id = 60")
	run(t, db, "INSERT INTO a VALUES (160, -8000000000000, -8000000000000)")
	run(t, db, "CREATE TABLE b (k text PRIMARY KEY, n i32)")
	for i := 0; i < 306; i++ {
		run(t, db, fmt.Sprintf("INSERT INTO b VALUES ('customer/acct/%03d', 1)", i))
	}
	run(t, db, "INSERT INTO b VALUES ('a', 2)")
	run(t, db, "INSERT INTO b VALUES ('z', 3)")
	run(t, db, "INSERT INTO b VALUES ('customer/b', 5)")
	run(t, db, "INSERT INTO b VALUES ('customer/a', 4)")
	return db
}

// byteaTableDB exercises the value codec's bytea branch (raw bytes): a multi-
// byte value (a-f hex), the empty byte string, embedded 0x00 bytes, a high byte (0xFF), a
// NULL, and a lone 0x00. The PK stays i32 (no bytea key this slice). Literals are the `\x`
// hex input form, adapting to the bytea column (spec/design/types.md §6).
func byteaTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, b bytea)")
	run(t, db, `INSERT INTO t VALUES (1, '\xdeadbeef')`)
	run(t, db, `INSERT INTO t VALUES (2, '\x')`)
	run(t, db, `INSERT INTO t VALUES (3, '\x000102')`)
	run(t, db, `INSERT INTO t VALUES (4, '\xff')`)
	run(t, db, "INSERT INTO t VALUES (5, NULL)")
	run(t, db, `INSERT INTO t VALUES (6, '\x00')`)
	return db
}

// Incompressible filler (spec/fileformat/format.md "Fixtures"): xorshift32(seed "JEDB") mapped
// to a 64-char alphabet (text) or raw bytes (bytea hex literals). High-entropy, so the LZ4
// encoder never wins store-smaller and the value deterministically stays PLAIN. Mirrors
// verify.rb's filler_text/filler_bytes; each call restarts at the seed.
const fillerAlpha64 = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"

func fillerStep(x uint32) uint32 {
	x ^= x << 13
	x ^= x >> 17
	return x ^ (x << 5)
}

func fillerText(n int) string {
	x := uint32(0x4A454442)
	var b strings.Builder
	for i := 0; i < n; i++ {
		x = fillerStep(x)
		b.WriteByte(fillerAlpha64[x%64])
	}
	return b.String()
}

func fillerBytesHex(n int) string {
	x := uint32(0x4A454442)
	var b strings.Builder
	for i := 0; i < n; i++ {
		x = fillerStep(x)
		fmt.Fprintf(&b, "%02x", x%256)
	}
	return b.String()
}

// overflowTableDB has large INCOMPRESSIBLE text + bytea values that spill OUT-OF-LINE PLAIN to
// overflow pages (spec/design/large-values.md §12): at page_size 256 a ~600/300-byte value
// exceeds RECORD_MAX (114); compression is attempted first (Slice B) but rejected by
// store-smaller, so the record holds a 0x02 pointer and the raw bytes live in a page_type-4
// chain. Row 1 spills both columns (multi-page chains), row 2 stays inline, row 3 is NULL/NULL.
// Must match the Ruby reference's OVERFLOW_TABLE (spec/fileformat/verify.rb).
func overflowTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, body text, blob bytea)")
	run(t, db, fmt.Sprintf("INSERT INTO t VALUES (1, '%s', '\\x%s')", fillerText(600), fillerBytesHex(300)))
	run(t, db, `INSERT INTO t VALUES (2, 'small', '\xcafe')`)
	run(t, db, "INSERT INTO t VALUES (3, NULL, NULL)")
	return db
}

// compressedTableDB has large COMPRESSIBLE values exercising Slice B's forms (large-values.md
// §13, format.md "Large values", lz4.md): row 1's "x"-run text and 0xAB-run bytea both become
// 0x03 inline-compressed; row 2's half-filler/half-run text compresses to ~200 B — smaller than
// plain but still over RECORD_MAX → 0x04 external-compressed (a chain carrying the COMPRESSED
// block); row 3 stays inline-plain; row 4 is NULL/NULL. Must match the Ruby reference's
// COMPRESSED_TABLE (spec/fileformat/verify.rb).
func compressedTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, body text, blob bytea)")
	run(t, db, fmt.Sprintf("INSERT INTO t VALUES (1, '%s', '\\x%s')", strings.Repeat("x", 600), strings.Repeat("ab", 200)))
	run(t, db, fmt.Sprintf("INSERT INTO t VALUES (2, '%s%s', NULL)", fillerText(200), strings.Repeat("y", 200)))
	run(t, db, `INSERT INTO t VALUES (3, 'tiny', '\xcafe')`)
	run(t, db, "INSERT INTO t VALUES (4, NULL, NULL)")
	return db
}

// uuidTableDB has a uuid PRIMARY KEY (the first golden with a NON-integer stored key — the
// load-bearing §8 cross-core key-path proof) plus a nullable uuid column. Exercises the value
// codec's fixed-16-byte uuid branch (no length prefix), the uuid key encoding (bare 16 bytes),
// a present and a NULL uuid value, and the nil/max boundary UUIDs. Must match the Ruby
// reference's UUID_TABLE (spec/fileformat/verify.rb).
func uuidTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id uuid PRIMARY KEY, ref uuid)")
	run(t, db, "INSERT INTO t VALUES "+
		"('00000000-0000-0000-0000-000000000000', '550e8400-e29b-41d4-a716-446655440000'), "+
		"('550e8400-e29b-41d4-a716-446655440000', NULL), "+
		"('f47ac10b-58cc-4372-a567-0e02b2c3d479', '00000000-0000-0000-0000-000000000000'), "+
		"('ffffffff-ffff-ffff-ffff-ffffffffffff', 'ffffffff-ffff-ffff-ffff-ffffffffffff')")
	return db
}

// defaultTableDB exercises the DEFAULT column constraint on disk — the catalog flags bit2 + the
// pre-evaluated default value (written after the typmod). Covers an int default, a text default,
// a DEFAULT NULL, a NOT NULL column with a default, a decimal default coerced to numeric(6,2),
// and a plain no-default column. Row 1 takes every default; row 2 provides all values.
func defaultTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, n i32 DEFAULT 0, note text DEFAULT 'none', "+
		"maybe i32 DEFAULT NULL, req i32 NOT NULL DEFAULT 7, amt numeric(6,2) DEFAULT 1.5, plain i16)")
	run(t, db, "INSERT INTO t (id) VALUES (1)")
	run(t, db, "INSERT INTO t VALUES (2, 42, 'hi', 5, 9, 2.00, 100)")
	return db
}

// defaultExprTableDB exercises EXPRESSION column defaults on disk (v8) — the catalog flags bit3
// (default_is_expr) + the expr-text written after the typmod: a `uuid DEFAULT uuidv7()`, an
// `i32 DEFAULT 1 + 1`, a CONSTANT default beside them (bit2), and a plain no-default column.
// EMPTY table — the catalog encoding is the cross-core proof; the per-row evaluation is covered
// by the conformance corpus (it is nondeterministic without an injected seed).
func defaultExprTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, g uuid DEFAULT uuidv7(), n i32 DEFAULT 1 + 1, "+
		"k i32 DEFAULT 7, plain i16)")
	return db
}

// containerDefaultTableDB covers expression defaults on array and range columns (format v92,
// spec/design/constraints.md §2): column flags bit3 without bit7, the text after the element
// reference. Must match spec/fileformat/verify.rb's CONTAINER_DEFAULT_TABLE.
func containerDefaultTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, tags text[] NOT NULL DEFAULT '{}', "+
		"xs i32[] DEFAULT ARRAY[1, 2], r i32range DEFAULT int4range(1, 5))")
	run(t, db, "INSERT INTO t (id) VALUES (1)")
	run(t, db, "INSERT INTO t VALUES (2, '{a}', NULL, 'empty')")
	return db
}

// varbytesLengthTableDB covers varbytes bodies whose length prefix takes one, two and three bytes
// (format v94): array elements, a composite field and constant defaults, each with a value past 65535
// bytes. Must match spec/fileformat/verify.rb's VARBYTES_LENGTH_TABLE.
func varbytesLengthTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	long := func(s string) string { return strings.Repeat(s, 70000) }
	run(t, db, "CREATE TYPE c AS (n i32, s text)")
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, tags text[], c c)")
	run(t, db, "INSERT INTO t VALUES (1, ARRAY['', '"+strings.Repeat("a", 127)+"', NULL, '"+
		strings.Repeat("b", 128)+"', '"+long("x")+"'], ROW(1, '"+long("y")+"')), (2, ARRAY['z'], ROW(2, 'short'))")
	run(t, db, "CREATE TABLE u (id i32 PRIMARY KEY, bins bytea[], d text DEFAULT '"+long("d")+
		"', j json DEFAULT '\""+long("j")+"\"')")
	run(t, db, "INSERT INTO u (id, bins) VALUES (1, ARRAY['\\x00'::bytea, '\\x"+strings.Repeat("01", 300)+
		"'::bytea, '\\x"+long("02")+"'::bytea])")
	return db
}

// generatedTableDB covers stored generated columns (format v55, spec/design/generated-columns.md
// §6): column flags bit7 is_generated with bit3, the generation text in the expr-text slot — scalar,
// NOT NULL text, array and range entries. EMPTY table — the catalog encoding is the cross-core proof.
func generatedTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, "+
		"g i32 GENERATED ALWAYS AS (a * 2) STORED, "+
		"s text NOT NULL GENERATED ALWAYS AS (a::text || 'x') STORED, "+
		"arr i32[] GENERATED ALWAYS AS (ARRAY[a, id]) STORED, "+
		"r i32range GENERATED ALWAYS AS (i32range(a, a + 1)) STORED)")
	return db
}

// generatedVirtualTableDB: virtual generated columns (format v62, spec/design/generated-columns.md
// §9): column flags bit0 generated_virtual with bit7 and bit3 on scalar, NOT NULL decimal(6,1), array
// and range entries, beside a stored one. Every row stores NULL in every virtual slot.
func generatedVirtualTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, a i32, "+
		"v i32 GENERATED ALWAYS AS (a * 2), "+
		"d decimal(6,1) NOT NULL GENERATED ALWAYS AS (coalesce(a, 0) / 3.0) VIRTUAL, "+
		"arr i32[] GENERATED ALWAYS AS (ARRAY[a, id]) VIRTUAL, "+
		"r i32range GENERATED ALWAYS AS (i32range(a, a + 1)), "+
		"s i32 GENERATED ALWAYS AS (a + 1) STORED)")
	run(t, db, "INSERT INTO t (id, a) VALUES (1, 10), (2, NULL)")
	return db
}

// timestampTableDB exercises the value codec's i64-instant branch (type code 8): a
// positive instant, a pre-1970 negative one, a BC-era one, the ±infinity sentinels, and a
// NULL. The literals parse to the same micros the golden stores. The PK stays i32.
func timestampTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, ts timestamp)")
	run(t, db, "INSERT INTO t VALUES (1, '2024-01-01 12:00:00')")
	run(t, db, "INSERT INTO t VALUES (2, '1969-12-31 23:59:59.5')")
	run(t, db, "INSERT INTO t VALUES (3, '0001-01-01 00:00:00 BC')")
	run(t, db, "INSERT INTO t VALUES (4, '-infinity')")
	run(t, db, "INSERT INTO t VALUES (5, 'infinity')")
	run(t, db, "INSERT INTO t VALUES (6, NULL)")
	return db
}

// timestamptzTableDB exercises the same 8-byte branch under type code 9; the +05 literal
// normalizes to UTC before storage.
func timestamptzTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, ts timestamptz)")
	run(t, db, "INSERT INTO t VALUES (1, '2024-01-01 12:00:00+00')")
	run(t, db, "INSERT INTO t VALUES (2, '2024-01-01 12:00:00+05')")
	run(t, db, "INSERT INTO t VALUES (3, '1969-12-31 23:59:59.5+00')")
	run(t, db, "INSERT INTO t VALUES (4, '-infinity')")
	run(t, db, "INSERT INTO t VALUES (5, 'infinity')")
	run(t, db, "INSERT INTO t VALUES (6, NULL)")
	return db
}

// intervalTableDB exercises the value codec's fixed 16-byte interval branch (type code 11):
// a positive multi-field value, a negative value, the zero interval, a months-only '1 mon'
// vs a span-equal-but-byte-distinct '30 days', and a NULL. The bare-string literals adapt.
func intervalTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, d interval)")
	run(t, db, "INSERT INTO t VALUES (1, '1 mon 2 days 03:04:05')")
	run(t, db, "INSERT INTO t VALUES (2, '-1 day')")
	run(t, db, "INSERT INTO t VALUES (3, '0 seconds')")
	run(t, db, "INSERT INTO t VALUES (4, '1 mon')")
	run(t, db, "INSERT INTO t VALUES (5, '30 days')")
	run(t, db, "INSERT INTO t VALUES (6, NULL)")
	return db
}

// intervalPKTableDB is a golden with a fixed-width SIGNED 16-byte stored key — the
// interval-span-i128 encoding (encoding.md §2.10). Rows store in canonical-span (= key) order:
// -1 mon < -1 day < 0 < 1 sec < 1 day < 1 mon < 100 years; all spans distinct (span-equal
// intervals collide on the span key). Inserted in ascending key order to match verify.rb's
// build_tree (the split shape is order-sensitive); the out-of-order proof is in the conformance test.
func intervalPKTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (k interval PRIMARY KEY, v i32)")
	run(t, db, "INSERT INTO t VALUES ('-1 mon', 6)")
	run(t, db, "INSERT INTO t VALUES ('-1 day', 5)")
	run(t, db, "INSERT INTO t VALUES ('0 seconds', 4)")
	run(t, db, "INSERT INTO t VALUES ('1 sec', 1)")
	run(t, db, "INSERT INTO t VALUES ('1 day', 2)")
	run(t, db, "INSERT INTO t VALUES ('1 mon', 3)")
	run(t, db, "INSERT INTO t VALUES ('100 years', 7)")
	return db
}

// float64TableDB exercises the value codec's 8-byte IEEE branch (type code 12): a positive
// fraction, a negative value, +0 and -0 (the sign bit is preserved on disk — distinct bytes), both
// infinities, a canonicalized NaN (stored as the single quiet pattern 0x7FF8…000), a NULL, and
// Float64 max (a full mantissa). Finite values enter via bare numeric literals (decimal
// adaptation); the specials enter via typed literals in INSERT ... SELECT (a VALUES slot takes only
// bare literals this slice — float.md). PK is i32 (no float key this slice — float PK → 0A000).
func float64TableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, d f64)")
	run(t, db, "INSERT INTO t VALUES (1, 1.5)")
	run(t, db, "INSERT INTO t VALUES (2, -2.5)")
	run(t, db, "INSERT INTO t VALUES (3, 0.0)")
	run(t, db, "INSERT INTO t SELECT 4, f64 '-0'")
	run(t, db, "INSERT INTO t SELECT 5, f64 'Infinity'")
	run(t, db, "INSERT INTO t SELECT 6, f64 '-Infinity'")
	run(t, db, "INSERT INTO t SELECT 7, f64 'NaN'")
	run(t, db, "INSERT INTO t VALUES (8, NULL)")
	run(t, db, "INSERT INTO t SELECT 9, f64 '1.7976931348623157e308'")
	return db
}

// float32TableDB exercises the value codec's 4-byte IEEE branch (type code 13): the same
// special-value coverage as float64TableDB (canonicalized NaN → 0x7FC00000) plus 100.25 (exactly
// representable in binary32). PK is i32 (no float key this slice).
func float32TableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, r f32)")
	run(t, db, "INSERT INTO t VALUES (1, 1.5)")
	run(t, db, "INSERT INTO t VALUES (2, -2.5)")
	run(t, db, "INSERT INTO t VALUES (3, 0.0)")
	run(t, db, "INSERT INTO t SELECT 4, f32 '-0'")
	run(t, db, "INSERT INTO t SELECT 5, f32 'Infinity'")
	run(t, db, "INSERT INTO t SELECT 6, f32 '-Infinity'")
	run(t, db, "INSERT INTO t SELECT 7, f32 'NaN'")
	run(t, db, "INSERT INTO t VALUES (8, NULL)")
	run(t, db, "INSERT INTO t VALUES (9, 100.25)")
	return db
}

// float64PKTableDB exercises a f64 PRIMARY KEY (the float-order-preserving key, encoding.md §2.8):
// the B-tree iterates float keys in the float total order (-Inf < finite < +Inf < NaN; -0 = +0).
// In-contract literal values only, so the image is cross-core byte-identical; the row set matches
// FLOAT64_PK_TABLE in spec/fileformat/verify.rb (insertion order is irrelevant — the PK store sorts).
func float64PKTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE fk (k f64 PRIMARY KEY, v i32)")
	run(t, db, "INSERT INTO fk VALUES (1.5, 1)")
	run(t, db, "INSERT INTO fk SELECT f64 '-Infinity', 2")
	run(t, db, "INSERT INTO fk VALUES (0.0, 3)")
	run(t, db, "INSERT INTO fk SELECT f64 'NaN', 4")
	run(t, db, "INSERT INTO fk VALUES (-1.5, 5)")
	run(t, db, "INSERT INTO fk SELECT f64 'Infinity', 6")
	return db
}

// float32PKTableDB is float64PKTableDB at binary32 width (the 4-byte float-order-preserving key §2.8).
func float32PKTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE fk (k f32 PRIMARY KEY, v i32)")
	run(t, db, "INSERT INTO fk VALUES (1.5, 1)")
	run(t, db, "INSERT INTO fk SELECT f32 '-Infinity', 2")
	run(t, db, "INSERT INTO fk VALUES (0.0, 3)")
	run(t, db, "INSERT INTO fk SELECT f32 'NaN', 4")
	run(t, db, "INSERT INTO fk VALUES (-1.5, 5)")
	run(t, db, "INSERT INTO fk SELECT f32 'Infinity', 6")
	return db
}

// dateTableDB exercises the value codec's date branch (type code 16): the 4-byte i32 day-count
// body (same int-be-signflip codec as i32). A positive date, a pre-1970 negative one, a BC-era
// one, the −infinity/+infinity sentinels (i32 min/max), and a NULL. The bare-string literals adapt
// to the date column. PK is i32 (spec/design/date.md).
func dateTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, d date)")
	run(t, db, "INSERT INTO t VALUES (1, '2024-01-15')")
	run(t, db, "INSERT INTO t VALUES (2, '1969-12-31')")
	run(t, db, "INSERT INTO t VALUES (3, '0044-03-15 BC')")
	run(t, db, "INSERT INTO t VALUES (4, '-infinity')")
	run(t, db, "INSERT INTO t VALUES (5, 'infinity')")
	run(t, db, "INSERT INTO t VALUES (6, NULL)")
	return db
}

// compositeTypeTableDB has a composite TYPE defined + persisted (v9) AND used by a column with
// stored values (S3): pins the recursive value codec — the null bitmap, a present-field body, and a
// NULL field's zero-byte omission (row 2's zip) — spec/design/composite.md §4.
func compositeTypeTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TYPE addr AS (street text NOT NULL, zip i32)")
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, home addr DEFAULT ROW('Elm', 1))")
	run(t, db, "INSERT INTO t VALUES (1, ROW('Main', 90210))")
	run(t, db, "INSERT INTO t VALUES (2, ROW('Oak', NULL))")
	return db
}

// temporalTypmodTableDB pins timestamp precision and interval qualifier typmods (v43 —
// spec/design/timestamp.md §8, interval.md §6.1): the temporal typmod slot on columns and composite
// fields; stored values are rounded/cut on INSERT. Must match spec/fileformat/verify.rb's
// TEMPORAL_TYPMOD_TABLE.
func temporalTypmodTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TYPE stamp AS (at timestamp(1), d interval minute)")
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, ts timestamp(3), tz timestamptz(0), "+
		"iv interval day to second(2))")
	run(t, db, "CREATE TABLE u (id i32 PRIMARY KEY, iy interval year, ip interval(4))")
	run(t, db, "CREATE TABLE v (id i32 PRIMARY KEY, s stamp)")
	run(t, db, "INSERT INTO t VALUES (1, '2024-01-01 12:00:00.1234', '2024-01-01 12:00:00.4+00', "+
		"'1 day 02:03:04.567'), (2, NULL, NULL, NULL)")
	run(t, db, "INSERT INTO u VALUES (1, '2 years 5 months', '1.23449'), (2, NULL, NULL)")
	run(t, db, "INSERT INTO v VALUES (1, ROW('2024-01-01 12:00:00.05', '3 minutes 20 seconds')), "+
		"(2, NULL)")
	return db
}

// compositeKeyTableDB has a composite-TYPED column as the PRIMARY KEY (the third container key,
// composite-field-slots, encoding.md §2.15 / composite.md §6) — distinct from compositePkTableDB (a
// flat tuple of scalar columns). The stored key is the per-field §2.2 nullable slots. Rows are
// INSERTed in ascending composite-key order (lexicographic — street, then zip breaking the 'Main'
// tie); the tree shape is insertion-order sensitive.
func compositeKeyTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TYPE addr AS (street text NOT NULL, zip i32 NOT NULL)")
	run(t, db, "CREATE TABLE t (id i32, home addr, PRIMARY KEY (home))")
	run(t, db, "INSERT INTO t VALUES (1, ROW('', -1))")
	run(t, db, "INSERT INTO t VALUES (2, ROW('Elm', 100))")
	run(t, db, "INSERT INTO t VALUES (3, ROW('Main', 5))")
	run(t, db, "INSERT INTO t VALUES (4, ROW('Main', 90210))")
	return db
}

// domainTableDB exercises domains (format v58, spec/design/domain.md §7): a domain PRIMARY KEY over a
// domain, a domain column with an expression DEFAULT, a varchar(5) domain with a "C" collation, an
// array of a domain, a domain over an array of a domain, and a composite with domain-typed fields.
func domainTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE DOMAIN posint AS i32 CHECK (VALUE > 0)")
	run(t, db, "CREATE DOMAIN small AS posint NOT NULL DEFAULT 1 CONSTRAINT lt100 CHECK (VALUE < 100)")
	run(t, db, "ALTER DOMAIN small ADD CONSTRAINT nv CHECK (VALUE <> 50) NOT VALID")
	run(t, db, `CREATE DOMAIN code AS varchar(5) COLLATE "C"`)
	run(t, db, "CREATE DOMAIN posints AS posint[] CHECK (cardinality(VALUE) < 4)")
	run(t, db, "CREATE TYPE pt AS (x posint, ys posint[])")
	run(t, db, "CREATE TABLE t (id small PRIMARY KEY, n posint DEFAULT 5, c code, ps posint[], arr posints, p pt)")
	run(t, db, "INSERT INTO t VALUES (1, 2, 'ab', '{1,2}', '{3}', ROW(4, '{5}'))")
	run(t, db, "INSERT INTO t VALUES (2, NULL, NULL, NULL, NULL, NULL)")
	return db
}

// functionTableDB exercises function definitions (format v76, catalog group 11, spec/fileformat/
// format.md *Function entry*; builtin-registration.md D12): an unnamed-parameter definition over
// int64_add, one with named parameters, a domain-typed parameter and a constant DEFAULT over
// int32_add, and one with an expression DEFAULT over text_upper; the table uses the domain.
func functionTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE DOMAIN posint AS i32 CHECK (VALUE > 0)")
	run(t, db, "CREATE FUNCTION my_add(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_add'")
	run(t, db, "CREATE FUNCTION dbl(a posint, b i32 DEFAULT 1) RETURNS i32 LANGUAGE internal AS 'int32_add'")
	run(t, db, "CREATE FUNCTION shout(s text DEFAULT 'x' || 'y') RETURNS text LANGUAGE internal AS 'text_upper' IMMUTABLE")
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, n posint)")
	run(t, db, "INSERT INTO t VALUES (1, 2)")
	run(t, db, "INSERT INTO t VALUES (2, NULL)")
	return db
}

// decimalWideTableDB: v61 wide and signed-scale numeric(p,s) (spec/fileformat/verify.rb
// DECIMAL_WIDE_TABLE): 16-byte slots at ±(10^38 − 1) and the 2^63/2^64 edges, negative and
// above-precision scales in slots, a variable-width numeric(39,2), and signed-scale typmods on a
// composite field, an array element and a domain. Integer literals past i64 are written as decimals.
func decimalWideTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSizeOf("decimal_wide_table.jed"), goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TYPE c AS (h numeric(4,-1), hs numeric(3,-2)[])")
	run(t, db, "CREATE DOMAIN dw AS numeric(20,-1)")
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, a numeric(38,0), b numeric(38,10), d numeric(25,-3), "+
		"h numeric(3,-2), f numeric(2,5), v numeric(39,2))")
	run(t, db, "CREATE TABLE u (id i32 PRIMARY KEY, x c, g dw)")
	n38 := strings.Repeat("9", 38)
	b := strings.Repeat("9", 28) + "." + strings.Repeat("9", 10)
	d := strings.Repeat("9", 25) + "000.0"
	v := strings.Repeat("9", 37) + ".99"
	run(t, db, "INSERT INTO t VALUES (1, "+n38+".0, "+b+", "+d+", 99900, 0.00099, "+v+"), "+
		"(2, -"+n38+".0, -"+b+", -"+d+", -99900, -0.00099, -"+v+"), (3, 0, 0, 0, 0, 0, 0), "+
		"(4, 1, 0.0000000001, 1000, 100, 0.00001, 0.01), (5, NULL, NULL, NULL, NULL, NULL, NULL), "+
		"(6, 18446744073709551616.0, -9223372036854775808.5, -18446744073709551615000.0, -100, -0.00001, 1.5), "+
		"(7, -9223372036854775809.0, 18446744073709551615.0000000001, 9223372036854775807000.0, NULL, 0, NULL)")
	run(t, db, "INSERT INTO u VALUES (1, ROW(12345, ARRAY[12345, NULL]), 123456789012345678904.0), (2, NULL, NULL)")
	return db
}

// arrayTypmodTableDB exercises array element typmods (format v59, spec/design/array.md §13): every
// element descriptor carries its scalar's typmod slot — on array columns, a composite's array field,
// and a domain's array base; a `dn[]` column takes its domain's typmod. Values are coerced on INSERT.
func arrayTypmodTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TYPE c AS (xs decimal(4,1)[])")
	run(t, db, "CREATE DOMAIN dn AS decimal(3,1)")
	run(t, db, "CREATE DOMAIN da AS varchar(2)[]")
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, n decimal(5,2)[], v varchar(3)[])")
	run(t, db, "CREATE TABLE z (id i32 PRIMARY KEY, p decimal[], s text[])")
	run(t, db, "CREATE TABLE u (id i32 PRIMARY KEY, ts timestamp(2)[], tz timestamptz(0)[], "+
		"iv interval day to second(1)[])")
	run(t, db, "CREATE TABLE w (id i32 PRIMARY KEY, x c, a dn[], b da)")
	run(t, db, `INSERT INTO t VALUES (1, '{{1.25,NULL},{3,4.5}}', '{ab,"xyz  "}'), (2, NULL, NULL)`)
	run(t, db, "INSERT INTO z VALUES (1, '{1.5}', '{a}'), (2, NULL, NULL)")
	run(t, db, `INSERT INTO u VALUES (1, '{"2024-01-01 12:00:00.125"}', `+
		`'{"2024-01-01 12:00:00.5+00"}', '{"1 day 02:03:04.56"}'), (2, NULL, NULL, NULL)`)
	run(t, db, `INSERT INTO w VALUES (1, ROW('{1.25,NULL}'), '{1.25}', '{"ab  ",cd}'), `+
		`(2, NULL, NULL, NULL)`)
	return db
}

// bpcharTableDB exercises bpchar (format v60, spec/design/bpchar.md §8): a char(4) PRIMARY KEY (the
// key strips the padding, the row keeps it), a char(3) column, an unbounded bpchar, a char(2)[] and a
// composite with a char(3) field. Must match spec/fileformat/verify.rb's BPCHAR_TABLE.
func bpcharTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TYPE pc AS (f char(3), g bpchar)")
	run(t, db, "CREATE TABLE t (code char(4) PRIMARY KEY, c character(3), b bpchar, tags char(2)[], p pc)")
	run(t, db, "INSERT INTO t VALUES ('zz', 'abc', NULL, '{}', ROW(NULL, NULL)), "+
		"('a', 'x', 'free  ', '{a,bc}', ROW('ab', 'y ')), ('b c', NULL, 'y', NULL, NULL)")
	return db
}

// timeTableDB exercises time (format v66, spec/design/time.md §5): a time PRIMARY KEY, a time(3)
// column, a time(2)[] column, and a composite with time(0) / time fields. Must match
// spec/fileformat/verify.rb's TIME_TABLE.
func timeTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TYPE span AS (starts time(0), ends time)")
	run(t, db, "CREATE TABLE t (k time PRIMARY KEY, a time(3), tags time(2)[])")
	run(t, db, "CREATE TABLE v (id i32 PRIMARY KEY, s span)")
	run(t, db, "INSERT INTO t VALUES ('00:00', '12:34:56.1234', '{10:00:00.123,NULL}'), "+
		"('01:02:03.5', NULL, NULL), ('24:00', '23:59:59.9996', '{}')")
	run(t, db, "INSERT INTO v VALUES (1, ROW('09:00:00.5', '10:30')), (2, NULL)")
	return db
}

// enumTableDB exercises enum types (format v57, spec/design/enum.md): an enum PRIMARY KEY, an enum[]
// column, a composite with an enum field, and an enum column with an expression DEFAULT. `meh` is
// added BEFORE 'ok', so its sort key is the two-byte midpoint `80 80`. Rows are INSERTed in key order.
func enumTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')")
	run(t, db, "ALTER TYPE mood ADD VALUE 'meh' BEFORE 'ok'")
	run(t, db, "CREATE TYPE mood_note AS (m mood, n i32)")
	run(t, db, "CREATE TABLE t (m mood PRIMARY KEY, ms mood[], note mood_note, d mood DEFAULT 'ok')")
	run(t, db, "INSERT INTO t VALUES ('sad', '{ok,meh}', ROW('happy', 1), 'ok')")
	run(t, db, "INSERT INTO t VALUES ('meh', NULL, ROW(NULL, 2), NULL)")
	run(t, db, "INSERT INTO t VALUES ('ok', '{}', NULL, 'sad')")
	run(t, db, "INSERT INTO t VALUES ('happy', '{happy,NULL,sad}', ROW('ok', NULL), 'happy')")
	return db
}

// arrayCompositeTableDB has a composite type used as an array ELEMENT type (array-of-composite,
// array.md §12 AC1): the catalog array-column entry carries a composite element descriptor
// (element_type_code 14 + "addr") and the value body recurses (an array body whose elements are
// composite bodies). Row 2's element has a NULL `zip` field (the composite null-bitmap inside an
// element); row 3 mixes a present composite element with a NULL element (the array HAS_NULLS bitmap).
func arrayCompositeTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TYPE addr AS (street text NOT NULL, zip i32)")
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, items addr[])")
	run(t, db, `INSERT INTO t VALUES (1, '{"(Main,90210)","(Side,5)"}')`)
	run(t, db, `INSERT INTO t VALUES (2, '{"(Oak,)"}')`)
	run(t, db, `INSERT INTO t VALUES (3, '{"(A,1)",NULL}')`)
	run(t, db, "INSERT INTO t VALUES (4, '{}')")
	run(t, db, "INSERT INTO t VALUES (5, NULL)")
	return db
}

// compositeArrayFieldTableDB has a composite type with an array-typed FIELD (array.md §12 — the
// mirror of array-of-composite): the catalog composite-type entry carries a code-15 array field
// (element_type_code 2 = i32) and the value body recurses (a composite body whose pts field is an
// array body). Row 2 has an empty array field {} (ndim 0); row 3 a NULL array field (the composite
// null-bitmap).
func compositeArrayFieldTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TYPE poly AS (name text, pts i32[])")
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, p poly)")
	run(t, db, "INSERT INTO t VALUES (1, ROW('a', '{10,20,30}'))")
	run(t, db, "INSERT INTO t VALUES (2, ROW('b', '{}'))")
	run(t, db, "INSERT INTO t VALUES (3, ROW('c', NULL))")
	return db
}

// compositeRangeFieldTableDB has a composite type with RANGE-typed fields (v41 — composite.md §3):
// the catalog composite-type entry carries code-17 range fields (element_type_code 2 = i32, 6 =
// decimal) and the value body recurses. Row 2 has the empty range and a NULL numrange field; row 3 a
// NULL i32range field and an unbounded-lower numrange.
func compositeRangeFieldTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TYPE booking AS (room text, span i32range, amt numrange)")
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, b booking)")
	run(t, db, "INSERT INTO t VALUES (1, ROW('a', '[1,5)', '[1.5,2.25]'))")
	run(t, db, "INSERT INTO t VALUES (2, ROW('b', 'empty', NULL))")
	run(t, db, "INSERT INTO t VALUES (3, ROW('c', NULL, '(,10)'))")
	return db
}

// nestedCompositeTableDB has nested composite types (a field whose type is another composite, by
// name) used by a column with a stored nested value (S3). point is created first (a referenced type
// must exist), but the on-disk order is name-sorted (line, point) — line sorts BEFORE the point it
// references, so the two-pass load (collect all, then resolve) is exercised; the row pins the
// recursive value codec descending through a composite field.
func nestedCompositeTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TYPE point AS (x i32 NOT NULL, y i32 NOT NULL)")
	run(t, db, "CREATE TYPE line AS (a point, b point)")
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, ln line)")
	run(t, db, "INSERT INTO t VALUES (1, ROW(ROW(1, 2), ROW(3, 4)))")
	return db
}

// sequenceTableDB pins the v12 sequence catalog entries (entry_kind 2 + name + six i64 fields +
// the flags byte) and the emission order — sequence entries before the table entry
// (spec/design/sequences.md §3). s1 is an ascending default sequence advanced three times
// (is_called true, last_value 3, the default MAXVALUE i64::MAX — a large positive i64); s2 is a
// fresh descending sequence (is_called false, negative increment/min/max/start — negative two's-
// complement i64 — plus CACHE 5 + CYCLE, exercising both flag bits and the cache field). A one-row
// table t follows, proving sequences and tables coexist in catalog order. Must match the Ruby
// reference's SEQUENCE_TABLE (spec/fileformat/verify.rb).
func sequenceTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE SEQUENCE s1")
	run(t, db, "SELECT nextval('s1')")
	run(t, db, "SELECT nextval('s1')")
	run(t, db, "SELECT nextval('s1')")
	run(t, db, "CREATE SEQUENCE s2 INCREMENT BY -2 MINVALUE -100 MAXVALUE -1 CACHE 5 CYCLE")
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)")
	run(t, db, "INSERT INTO t VALUES (1, 10)")
	return db
}

// serialTableDB pins the v13 OWNED-sequence link (the has_owner flag bit + the owner table-name/
// column-ordinal tail). The serial column id desugars to an i32 column that is NOT NULL (via the PK)
// with an expression DEFAULT nextval('t_id_seq'), and an OWNED sequence t_id_seq created alongside;
// one INSERT advances it once (is_called true, last_value 1). Must match the Ruby reference's
// SERIAL_TABLE (spec/fileformat/verify.rb), spec/design/sequences.md §12.
func serialTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id serial PRIMARY KEY, v text)")
	run(t, db, "INSERT INTO t (v) VALUES ('hello')")
	return db
}

// identityTableDB pins the v15 IDENTITY column flag bits (bit4 is_identity, bit5 identity_always)
// for both kinds, atop the same serial-shaped owned-sequence bytes. id is GENERATED ALWAYS
// (flags bit1+bit3+bit4+bit5), n is GENERATED BY DEFAULT (flags bit1+bit3+bit4); each gets an owned
// default-i64 sequence + an expression DEFAULT nextval('<seq>'). One INSERT advances both. Must
// match the Ruby reference's IDENTITY_TABLE (spec/fileformat/verify.rb), spec/design/sequences.md §13.
func identityTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, "+
		"n int GENERATED BY DEFAULT AS IDENTITY, v text)")
	run(t, db, "INSERT INTO t (v) VALUES ('hi')")
	return db
}

// viewTableDB (v38, check options v39): three entry_kind = 5 view entries after the table entry, in
// name order (n, v, w) — the frozen `*` expansion with a CASCADED check option, a column-list rename
// with a view dependency and a LOCAL check option, and a table dependency with zero columns and no
// check option. Must match the Ruby reference's VIEW_TABLE (spec/fileformat/verify.rb),
// spec/design/views.md §3.
func viewTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (a i32 PRIMARY KEY, b text)")
	run(t, db, "INSERT INTO t VALUES (1, 'x'), (2, 'y')")
	run(t, db, "CREATE VIEW v AS SELECT * FROM t WHERE a > 0 WITH CHECK OPTION")
	run(t, db, "CREATE VIEW w (x) AS SELECT a FROM v WITH LOCAL CHECK OPTION")
	run(t, db, "CREATE VIEW n AS SELECT count(*) AS c FROM t")
	return db
}

// matviewTableDB is the matview_table.jed golden (format_version 63,
// spec/design/materialized-views.md §5): a populated materialized view with a unique index, an
// unpopulated one, and a view over the first (a dep_kind 1 dependency). Must match the Ruby
// reference's MATVIEW_TABLE.
func matviewTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (a i32 PRIMARY KEY, b text)")
	run(t, db, "INSERT INTO t VALUES (1, 'x'), (2, 'y'), (3, NULL)")
	run(t, db, "CREATE MATERIALIZED VIEW mv AS SELECT a, b FROM t WHERE a > 1")
	run(t, db, "CREATE UNIQUE INDEX mv_a ON mv (a)")
	run(t, db, "CREATE MATERIALIZED VIEW mz AS SELECT * FROM t WITH NO DATA")
	run(t, db, "CREATE VIEW w AS SELECT a FROM mv")
	return db
}

// viewOptionsTableDB is the view_options_table.jed golden (format_version 48, spec/design/views.md
// §6/§16): column defaults, the view flags byte, sequence and type dependencies, and a view entry
// spanning catalog pages.
func viewOptionsTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TYPE addr AS (street text, zip i32)")
	run(t, db, "CREATE SEQUENCE s")
	run(t, db, "CREATE TABLE t (a i32 PRIMARY KEY, b text)")
	run(t, db, "CREATE VIEW d WITH (security_barrier, security_invoker) AS SELECT a, b, nextval('s') AS n, NULL::addr AS x FROM t")
	run(t, db, "ALTER VIEW d ALTER b SET DEFAULT 'z', ALTER a SET DEFAULT 1 + 1")
	run(t, db, "CREATE VIEW long_v AS SELECT 1 AS c1, 2 AS c2, 3 AS c3, 4 AS c4, 5 AS c5, 6 AS c6, 7 AS c7, 8 AS c8, 9 AS c9, 10 AS c10, 11 AS c11, 12 AS c12, 13 AS c13, 14 AS c14, 15 AS c15, 16 AS c16, 17 AS c17, 18 AS c18, 19 AS c19, 20 AS c20, 21 AS c21, 22 AS c22, 23 AS c23, 24 AS c24, 25 AS c25, 26 AS c26, 27 AS c27, 28 AS c28, 29 AS c29, 30 AS c30")
	return db
}

// collationTableDB is a reference-only COLLATION (v18 — entry_kind 3 metadata entry + per-column
// collations): the loaded unicode collation (the real version-pinned CLDR-DUCET root, UCA/UCD
// 17.0.0) as the per-database default (is_default), a column with explicit COLLATE "unicode" (flags
// bit6 + name), an un-annotated column inheriting the default (bit6 + name), and an explicit
// COLLATE "C" column (no collation). unicode is NOT imported — it is provided by a loaded bundle, and
// its metadata entry is emitted because the schema references it. Must match the Ruby COLLATION_TABLE.
func collationTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	if err := db.SetDefaultCollation(context.Background(), "unicode"); err != nil { // loaded — no import
		t.Fatalf("set default: %v", err)
	}
	run(t, db, `CREATE TABLE t (id i32 PRIMARY KEY, name text COLLATE "unicode", `+
		`plain text, byteorder text COLLATE "C")`)
	run(t, db, `INSERT INTO t VALUES (1, 'a', 'b', 'z')`)
	run(t, db, `INSERT INTO t VALUES (2, 'z', 'a', 'a')`)
	return db
}

// collationPKTableDB: a collated text PRIMARY KEY + a collated secondary index (slice 1e,
// encoding.md §2.12) — both keys store the unicode UCA sort key, so the B-tree iterates in
// collation order. unicode is loaded (not the default; its entry is emitted because the columns
// reference it). Must match the Ruby reference's COLLATION_PK_TABLE.
func collationPKTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, `CREATE TABLE t (name text COLLATE "unicode" PRIMARY KEY, tag text COLLATE "unicode")`)
	run(t, db, `CREATE INDEX t_tag_idx ON t (tag)`)
	// Inserted out of collation order; stored in collation order ('a' < 'z' by the sort key).
	run(t, db, `INSERT INTO t VALUES ('z', 'a')`)
	run(t, db, `INSERT INTO t VALUES ('a', 'b')`)
	return db
}

// collationArrayTableDB builds collation_array_table.jed (format v36): a collated text[] PRIMARY KEY
// + a collated text[] secondary index. Each present element of both keys stores its `unicode` sort
// key (encoding.md §2.14), so the rows are stored {a} < {a,Z} < {A} < {b}. Must match the Ruby
// reference's COLLATION_ARRAY_TABLE.
func collationArrayTableDB(t *testing.T) *Session {
	db := mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
	run(t, db, `CREATE TABLE t (k text[] COLLATE "unicode" PRIMARY KEY, tags text[] COLLATE "unicode")`)
	run(t, db, `CREATE INDEX t_tags_idx ON t (tags)`)
	// Inserted in collation key order — the tree shape the Ruby reference builds.
	run(t, db, `INSERT INTO t VALUES ('{a}', NULL)`)
	run(t, db, `INSERT INTO t VALUES ('{a,Z}', '{a}')`)
	run(t, db, `INSERT INTO t VALUES ('{A}', '{b,NULL}')`)
	run(t, db, `INSERT INTO t VALUES ('{b}', '{z}')`)
	return db
}

// WRITE side: serializing the in-memory database reproduces the golden byte-exactly.
func TestWriteMatchesGoldens(t *testing.T) {
	loadFixtureBundle(t) // the unicode-collated goldens need the bundle loaded (collation.md §4)
	cases := []struct {
		name  string
		build func(*testing.T) *Session
	}{
		{"empty_db.jed", func(*testing.T) *Session {
			return mustSession(newInMemoryWithPageSize(goldenPageSize, goldenEnv()), SessionOptions{})
		}},
		{"overflow_table.jed", overflowTableDB},
		{"compressed_table.jed", compressedTableDB},
		{"one_table_empty.jed", oneTableEmptyDB},
		{"row_count_table.jed", rowCountTableDB},
		{"statistics_table.jed", statisticsTableDB},
		{"statistics_terms_table.jed", statisticsTermsTableDB},
		{"statistics_decimal_table.jed", statisticsDecimalTableDB},
		{"pk_table.jed", pkTableDB},
		{"text_table.jed", textTableDB},
		{"varchar_table.jed", varcharTableDB},
		{"bool_table.jed", boolTableDB},
		{"bool_pk_table.jed", boolPKTableDB},
		{"decimal_table.jed", decimalTableDB},
		{"decimal_fixed_table.jed", decimalFixedTableDB},
		{"decimal_wide_table.jed", decimalWideTableDB},
		{"compact_leaf_table.jed", compactLeafTableDB},
		{"multiway_split.jed", multiwaySplitDB},
		{"bytea_table.jed", byteaTableDB},
		{"text_pk_table.jed", textPKTableDB},
		{"bytea_pk_table.jed", byteaPKTableDB},
		{"decimal_pk_table.jed", decimalPKTableDB},
		{"uuid_table.jed", uuidTableDB},
		{"default_table.jed", defaultTableDB},
		{"default_expr_table.jed", defaultExprTableDB},
		{"container_default_table.jed", containerDefaultTableDB},
		{"varbytes_length_table.jed", varbytesLengthTableDB},
		{"generated_table.jed", generatedTableDB},
		{"generated_virtual_table.jed", generatedVirtualTableDB},
		{"timestamp_table.jed", timestampTableDB},
		{"timestamptz_table.jed", timestamptzTableDB},
		{"interval_table.jed", intervalTableDB},
		{"interval_pk_table.jed", intervalPKTableDB},
		{"float64_table.jed", float64TableDB},
		{"float32_table.jed", float32TableDB},
		{"float64_pk_table.jed", float64PKTableDB},
		{"float32_pk_table.jed", float32PKTableDB},
		{"date_table.jed", dateTableDB},
		{"nopk_table.jed", nopkTableDB},
		{"composite_pk_table.jed", compositePKTableDB},
		{"check_table.jed", checkTableDB},
		{"index_table.jed", indexTableDB},
		{"unique_table.jed", uniqueTableDB},
		{"expr_index_table.jed", exprIndexTableDB},
		{"partial_index_table.jed", partialIndexTableDB},
		{"ordered_index_table.jed", orderedIndexTableDB},
		{"timezone_index_table.jed", timezoneIndexTableDB},
		{"hostfunc_index_table.jed", hostfuncIndexTableDB},
		{"hostfunc_check_table.jed", hostfuncCheckTableDB},
		{"hostfunc_generated_table.jed", hostfuncGeneratedTableDB},
		{"hostfunc_generic_index_table.jed", hostfuncGenericIndexTableDB},
		{"gin_array_table.jed", ginArrayTableDB},
		{"gin_gap_table.jed", ginGapTableDB},
		{"gin_uuid_table.jed", ginUuidTableDB},
		{"gin_float_table.jed", ginFloatTableDB},
		{"gin_interval_table.jed", ginIntervalTableDB},
		{"gin_jsonb_table.jed", ginJsonbTableDB},
		{"gin_multi_table.jed", ginMultiTableDB},
		{"gin_text_table.jed", ginTextTableDB},
		{"gin_decimal_bytea_table.jed", ginDecimalByteaTableDB},
		{"fk_table.jed", fkTableDB},
		{"composite_type_table.jed", compositeTypeTableDB},
		{"temporal_typmod_table.jed", temporalTypmodTableDB},
		{"composite_key_table.jed", compositeKeyTableDB},
		{"enum_table.jed", enumTableDB},
		{"domain_table.jed", domainTableDB},
		{"function_table.jed", functionTableDB},
		{"operator_table.jed", operatorTableDB},
		{"set_function_table.jed", setFunctionTableDB},
		{"window_function_table.jed", windowFunctionTableDB},
		{"array_typmod_table.jed", arrayTypmodTableDB},
		{"bpchar_table.jed", bpcharTableDB},
		{"time_table.jed", timeTableDB},
		{"nested_composite_table.jed", nestedCompositeTableDB},
		{"array_table.jed", arrayTableDB},
		{"range_table.jed", rangeTableDB},
		{"range_pk_table.jed", rangePKTableDB},
		{"array_pk_table.jed", arrayPKTableDB},
		{"gist_range_table.jed", gistRangeTableDB},
		{"gist_scalar_table.jed", gistScalarTableDB},
		{"gist_expression_table.jed", gistExpressionTableDB},
		{"gist_exclude_table.jed", gistExcludeTableDB},
		{"exclude_followon_table.jed", excludeFollowonTableDB},
		{"gist_followon_table.jed", gistFollowonTableDB},
		{"array_composite_table.jed", arrayCompositeTableDB},
		{"composite_array_field_table.jed", compositeArrayFieldTableDB},
		{"composite_range_field_table.jed", compositeRangeFieldTableDB},
		{"sequence_table.jed", sequenceTableDB},
		{"serial_table.jed", serialTableDB},
		{"identity_table.jed", identityTableDB},
		{"view_table.jed", viewTableDB},
		{"matview_table.jed", matviewTableDB},
		{"view_options_table.jed", viewOptionsTableDB},
		{"collation_table.jed", collationTableDB},
		{"collation_pk_table.jed", collationPKTableDB},
		{"collation_array_table.jed", collationArrayTableDB},
		{"json_table.jed", jsonTableDB},
		{"jsonb_table.jed", jsonbTableDB},
		{"jsonpath_table.jed", jsonpathTableDB},
		{"tall_tree.jed", tallTreeDB},
		{"max_sep_table.jed", maxSepTableDB},
	}
	for _, c := range cases {
		image, err := c.build(t).toImage(goldenPageSizeOf(c.name), 1)
		if err != nil {
			t.Fatalf("%s: serialize: %v", c.name, err)
		}
		if dir := os.Getenv("JED_WRITE_GOLDENS"); dir != "" {
			// Provisional goldens for a format change, until the Ruby reference regenerates them.
			if err := os.WriteFile(filepath.Join(dir, c.name), image, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if want := fixture(t, c.name); !bytes.Equal(image, want) {
			t.Errorf("%s: serialized bytes differ (got %d B, want %d B)", c.name, len(image), len(want))
		}
	}
}

// READ side: loading a golden reproduces the same rows the builder produced. The
// torn-meta goldens must read through the valid slot to the pk_table content.
func TestReadGoldensReproducesRows(t *testing.T) {
	loadFixtureBundle(t) // the unicode-collated goldens open via a loaded bundle (collation.md §4)
	cases := []struct {
		name  string
		build func(*testing.T) *Session
		table string
	}{
		{"one_table_empty.jed", oneTableEmptyDB, "t"},
		{"row_count_table.jed", rowCountTableDB, "t"},
		{"overflow_table.jed", overflowTableDB, "t"},
		{"compressed_table.jed", compressedTableDB, "t"},
		{"pk_table.jed", pkTableDB, "t"},
		{"text_table.jed", textTableDB, "t"},
		{"bool_table.jed", boolTableDB, "t"},
		{"bool_pk_table.jed", boolPKTableDB, "t"},
		{"decimal_table.jed", decimalTableDB, "t"},
		{"decimal_fixed_table.jed", decimalFixedTableDB, "t"},
		{"decimal_wide_table.jed", decimalWideTableDB, "t"},
		{"decimal_wide_table.jed", decimalWideTableDB, "u"},
		{"bytea_table.jed", byteaTableDB, "t"},
		{"text_pk_table.jed", textPKTableDB, "t"},
		{"bytea_pk_table.jed", byteaPKTableDB, "t"},
		{"decimal_pk_table.jed", decimalPKTableDB, "t"},
		{"uuid_table.jed", uuidTableDB, "t"},
		{"default_table.jed", defaultTableDB, "t"},
		{"default_expr_table.jed", defaultExprTableDB, "t"},
		{"container_default_table.jed", containerDefaultTableDB, "t"},
		{"varbytes_length_table.jed", varbytesLengthTableDB, "t"},
		{"varbytes_length_table.jed", varbytesLengthTableDB, "u"},
		{"timestamp_table.jed", timestampTableDB, "t"},
		{"timestamptz_table.jed", timestamptzTableDB, "t"},
		{"interval_table.jed", intervalTableDB, "t"},
		{"interval_pk_table.jed", intervalPKTableDB, "t"},
		{"float64_table.jed", float64TableDB, "t"},
		{"float32_table.jed", float32TableDB, "t"},
		{"float64_pk_table.jed", float64PKTableDB, "fk"},
		{"float32_pk_table.jed", float32PKTableDB, "fk"},
		{"date_table.jed", dateTableDB, "t"},
		{"nopk_table.jed", nopkTableDB, "r"},
		{"composite_pk_table.jed", compositePKTableDB, "t"},
		{"check_table.jed", checkTableDB, "t"},
		{"index_table.jed", indexTableDB, "t"},
		{"unique_table.jed", uniqueTableDB, "t"},
		{"expr_index_table.jed", exprIndexTableDB, "t"},
		{"partial_index_table.jed", partialIndexTableDB, "t"},
		{"ordered_index_table.jed", orderedIndexTableDB, "t"},
		{"timezone_index_table.jed", timezoneIndexTableDB, "t"},
		{"gin_array_table.jed", ginArrayTableDB, "t"},
		{"gin_gap_table.jed", ginGapTableDB, "t"},
		{"gin_uuid_table.jed", ginUuidTableDB, "t"},
		{"gin_float_table.jed", ginFloatTableDB, "t"},
		{"gin_interval_table.jed", ginIntervalTableDB, "t"},
		{"gin_jsonb_table.jed", ginJsonbTableDB, "t"},
		{"gin_multi_table.jed", ginMultiTableDB, "t"},
		{"gin_text_table.jed", ginTextTableDB, "t"},
		{"gin_decimal_bytea_table.jed", ginDecimalByteaTableDB, "t"},
		{"fk_table.jed", fkTableDB, "c"},
		{"composite_type_table.jed", compositeTypeTableDB, "t"},
		{"temporal_typmod_table.jed", temporalTypmodTableDB, "t"},
		{"temporal_typmod_table.jed", temporalTypmodTableDB, "u"},
		{"temporal_typmod_table.jed", temporalTypmodTableDB, "v"},
		{"composite_key_table.jed", compositeKeyTableDB, "t"},
		{"time_table.jed", timeTableDB, "t"},
		{"time_table.jed", timeTableDB, "v"},
		{"enum_table.jed", enumTableDB, "t"},
		{"domain_table.jed", domainTableDB, "t"},
		{"function_table.jed", functionTableDB, "t"},
		{"operator_table.jed", operatorTableDB, "t"},
		{"set_function_table.jed", setFunctionTableDB, "t"},
		{"window_function_table.jed", windowFunctionTableDB, "t"},
		{"nested_composite_table.jed", nestedCompositeTableDB, "t"},
		{"array_table.jed", arrayTableDB, "t"},
		{"range_table.jed", rangeTableDB, "t"},
		{"range_pk_table.jed", rangePKTableDB, "t"},
		{"array_pk_table.jed", arrayPKTableDB, "k"},
		{"gist_range_table.jed", gistRangeTableDB, "t"},
		{"gist_scalar_table.jed", gistScalarTableDB, "t"},
		{"gist_expression_table.jed", gistExpressionTableDB, "t"},
		{"gist_exclude_table.jed", gistExcludeTableDB, "booking"},
		{"exclude_followon_table.jed", excludeFollowonTableDB, "t"},
		{"gist_followon_table.jed", gistFollowonTableDB, "t"},
		{"array_composite_table.jed", arrayCompositeTableDB, "t"},
		{"composite_array_field_table.jed", compositeArrayFieldTableDB, "t"},
		{"composite_range_field_table.jed", compositeRangeFieldTableDB, "t"},
		{"sequence_table.jed", sequenceTableDB, "t"},
		{"serial_table.jed", serialTableDB, "t"},
		{"identity_table.jed", identityTableDB, "t"},
		{"view_table.jed", viewTableDB, "t"},
		{"matview_table.jed", matviewTableDB, "mv"},
		{"view_options_table.jed", viewOptionsTableDB, "t"},
		{"collation_table.jed", collationTableDB, "t"},
		{"collation_pk_table.jed", collationPKTableDB, "t"},
		{"collation_array_table.jed", collationArrayTableDB, "t"},
		{"json_table.jed", jsonTableDB, "t"},
		{"jsonb_table.jed", jsonbTableDB, "t"},
		{"jsonpath_table.jed", jsonpathTableDB, "t"},
		{"tall_tree.jed", tallTreeDB, "t"},
		{"max_sep_table.jed", maxSepTableDB, "m"},
		{"torn_meta_slot0.jed", pkTableDB, "t"},
		{"torn_meta_slot1.jed", pkTableDB, "t"},
	}
	for _, c := range cases {
		loaded, err := loadEngine(fixture(t, c.name), goldenEnv())
		if err != nil {
			t.Fatalf("load %s: %v", c.name, err)
		}
		got := loaded.rowsInKeyOrder(c.table)
		want := c.build(t).rowsInKeyOrder(c.table)
		if !reflect.DeepEqual(goldenComparableRows(got), goldenComparableRows(want)) {
			t.Errorf("%s: rows differ\n  got:  %v\n  want: %v", c.name, got, want)
		}
	}

	// Empty database: zero tables, and a missing table reads as absent.
	empty, err := loadEngine(fixture(t, "empty_db.jed"), NewEnvironment())
	if err != nil {
		t.Fatalf("load empty_db: %v", err)
	}
	if _, ok := empty.table("t"); ok {
		t.Errorf("empty_db should have no tables")
	}
}

// READ side, FK match type: the v40 match_full bit of the actions byte decodes exactly — only
// c_x_y_fkey is MATCH FULL (a rows-only check cannot see it).
func TestReadGoldenFKMatchFull(t *testing.T) {
	loaded, err := loadEngine(fixture(t, "fk_table.jed"), NewEnvironment())
	if err != nil {
		t.Fatalf("load fk_table: %v", err)
	}
	c, ok := loaded.table("c")
	if !ok {
		t.Fatalf("table c missing")
	}
	var got []string
	for _, fk := range c.ForeignKeys {
		got = append(got, fmt.Sprintf("%s=%v", fk.Name, fk.MatchFull))
	}
	want := []string{"c_code_fk=false", "c_mgr_fkey=false", "c_pid_fkey=false", "c_x_y_fkey=true"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("match_full = %v, want %v", got, want)
	}
}

// READ side, catalog detail: column names, types, and flags survive exactly (a read
// bug in an unexercised flag would otherwise slip past a rows-only check).
func TestReadGoldenReconstructsCatalog(t *testing.T) {
	loaded, err := loadEngine(fixture(t, "pk_table.jed"), NewEnvironment())
	if err != nil {
		t.Fatalf("load pk_table: %v", err)
	}
	tbl, ok := loaded.table("t")
	if !ok {
		t.Fatalf("table t missing")
	}
	if tbl.Name != "t" || len(tbl.Columns) != 2 {
		t.Fatalf("unexpected table shape: %+v", tbl)
	}
	id, v := tbl.Columns[0], tbl.Columns[1]
	if id.Name != "id" || id.Type.ScalarTy() != scalarInt32 || !id.PrimaryKey || !id.NotNull {
		t.Errorf("column id wrong: %+v", id)
	}
	if v.Name != "v" || v.Type.ScalarTy() != scalarInt16 || v.PrimaryKey || v.NotNull {
		t.Errorf("column v wrong: %+v", v)
	}
	// A NULL value round-trips (id 3's v).
	rows := loaded.rowsInKeyOrder("t")
	if rows[2][0].IsNull() || rows[2][0].num != 3 || !rows[2][1].IsNull() {
		t.Errorf("row 3 should be (3, NULL), got %v", rows[2])
	}
}

// A no-PK table's monotonic rowid counter must be reconstructed on load, so inserts
// after a load don't collide with persisted rowids (the step-6 mutation fix).
func TestRowidCounterSurvivesLoad(t *testing.T) {
	db := nopkTableDB(t) // existing rows take rowids 0, 1, 2 (built at goldenPageSize)
	image, err := db.toImage(goldenPageSize, 1)
	if err != nil {
		t.Fatalf("serialize: %v", err)
	}
	loaded, err := loadEngine(image, NewEnvironment())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	// The next insert must get rowid 3, not 0 — otherwise it collides (23505).
	if _, err := queryOutcome(loaded, "INSERT INTO r VALUES (10, 100)", nil); err != nil {
		t.Fatalf("insert after load should not collide: %v", err)
	}
	if got := len(loaded.rowsInKeyOrder("r")); got != 4 {
		t.Errorf("expected 4 rows after load+insert, got %d", got)
	}
}

func TestRowidLoadsOnlyLastLeaf(t *testing.T) {
	db := newEngine()
	mustExec(t, db, "CREATE TABLE r (v i64)")
	mustExec(t, db, "INSERT INTO r SELECT g FROM generate_series(1,4096) g")
	mustExec(t, db, "DELETE FROM r WHERE v=1")
	image, err := db.toImage(8192, 1)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := loadEngine(image, NewEnvironment())
	if err != nil {
		t.Fatal(err)
	}
	if n := loaded.ResidentLeaves(); n != 1 {
		t.Fatalf("expected only the last rowid leaf, got %d", n)
	}
	// The maximum key equals the count after the delete.
	mustExec(t, loaded, "INSERT INTO r VALUES (4097)")
	if got := len(loaded.rowsInKeyOrder("r")); got != 4096 {
		t.Fatalf("unexpected row count %d", got)
	}
}

// A column DEFAULT survives serialize→load: a fresh INSERT omitting the defaulted columns
// applies the *persisted* defaults — proving the default value (not just its byte length)
// round-trips through the catalog (constraints.md §2).
func TestDefaultSurvivesLoad(t *testing.T) {
	loaded, err := loadEngine(fixture(t, "default_table.jed"), NewEnvironment())
	if err != nil {
		t.Fatalf("load default_table: %v", err)
	}
	run(t, loaded, "INSERT INTO t (id) VALUES (3)")
	rows := loaded.rowsInKeyOrder("t")
	last := rows[len(rows)-1]
	// id=3 takes every persisted default: n=0, note='none', maybe=NULL, req=7, plain=NULL.
	if last[0].num != 3 || last[1].num != 0 || last[2].str() != "none" ||
		last[3].kind != ValNull || last[4].num != 7 || last[6].kind != ValNull {
		t.Errorf("persisted defaults not applied: %v", last)
	}
}

// The default 8 KiB page size also round-trips (goldens stay at 256 for reviewable
// hex, but the real default must work too).
func TestRoundTripAtDefaultPageSize(t *testing.T) {
	// Built at 8192 so the in-memory tree is sized for it (fan-out tracks the page size — format.md).
	db := mustSession(newInMemoryWithPageSize(8192, goldenEnv()), SessionOptions{})
	run(t, db, "CREATE TABLE t (id i32 PRIMARY KEY, v i16)")
	for i := int64(1); i <= 20; i++ {
		v := fmt.Sprintf("%d", i*10)
		if i == 3 {
			v = "NULL"
		}
		run(t, db, fmt.Sprintf("INSERT INTO t VALUES (%d, %s)", i, v))
	}
	image, err := db.toImage(8192, 1)
	if err != nil {
		t.Fatalf("serialize: %v", err)
	}
	loaded, err := loadEngine(image, NewEnvironment())
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if !reflect.DeepEqual(loaded.rowsInKeyOrder("t"), db.rowsInKeyOrder("t")) {
		t.Errorf("8 KiB round trip changed rows")
	}
	// Re-serializing the loaded database yields identical bytes (determinism).
	again, err := loaded.toImage(8192, 1)
	if err != nil {
		t.Fatalf("re-serialize: %v", err)
	}
	if !bytes.Equal(again, image) {
		t.Errorf("re-serialized bytes differ from the original")
	}
}

// Format-internal unit tests: the CRC vector, type-code mapping, determinism.
func TestCRC32KnownVector(t *testing.T) {
	if got := crc32IEEE([]byte("123456789")); got != 0xCBF43926 {
		t.Errorf("crc32(\"123456789\") = %#08x, want 0xCBF43926", got)
	}
}

func TestCRC32IncrementalCompositionAndPageCoverage(t *testing.T) {
	payload := make([]byte, 8192)
	for i := range payload {
		payload[i] = byte(i*37 + i/7 + 11)
	}
	want := crc32IEEE(payload)
	for split := 0; split <= len(payload); split++ {
		checksum := crc32.Update(0, crc32.IEEETable, payload[:split])
		checksum = crc32.Update(checksum, crc32.IEEETable, payload[split:])
		if checksum != want {
			t.Fatalf("incremental CRC at split %d = %#08x, want %#08x", split, checksum, want)
		}
	}

	page := make([]byte, goldenPageSize)
	for i := range page {
		page[i] = byte(i*29 + 7)
	}
	covered := append(append([]byte{}, page[:12]...), page[pageHeader:]...)
	if got, want := pageCRC(page), crc32IEEE(covered); got != want {
		t.Fatalf("page CRC = %#08x, covered-byte CRC = %#08x", got, want)
	}
	original := pageCRC(page)
	for i := 12; i < pageHeader; i++ {
		page[i] ^= 0xFF
	}
	if got := pageCRC(page); got != original {
		t.Fatalf("checksum field affected page CRC: got %#08x, want %#08x", got, original)
	}
	for _, offset := range []int{0, 11, pageHeader, len(page) - 1} {
		before := pageCRC(page)
		page[offset] ^= 0x80
		if got := pageCRC(page); got == before {
			t.Fatalf("protected offset %d did not affect page CRC", offset)
		}
		page[offset] ^= 0x80
	}
}

// TestPreloadedTypmodRoundTrip checks every preloaded type's directory typmod packing
// (layout-classes.md §13.8): unpack(pack(tm)) == tm, none packs to -1, and every preloaded type is a
// directory identity with an empty component at version 1.
func TestPreloadedTypmodRoundTrip(t *testing.T) {
	for _, e := range preloadedEntries {
		id := preloadedDirIdent(e)
		if id.componentID != "" || id.version != preloadedTypeVersion || id.name != e.name {
			t.Errorf("%s: directory identity %+v", e.name, id)
		}
		if e.typmodOf(typmod{}) != -1 {
			t.Errorf("%s: no typmod should pack to -1", e.name)
		}
	}
	u32 := func(n uint32) *uint32 { return &n }
	cases := []struct {
		e  *hostTypeEntry
		tm typmod
		v  int32
	}{
		{textHostType, typmod{VarcharLen: u32(1)}, 1},
		{textHostType, typmod{VarcharLen: u32(10485760)}, 10485760},
		{bpcharHostType, typmod{VarcharLen: u32(3)}, 3},
		{decimalHostType, typmod{Decimal: &decimalTypmod{Precision: 10, Scale: 2}}, 10<<16 | 2},
		{decimalHostType, typmod{Decimal: &decimalTypmod{Precision: 5, Scale: -3}}, 5<<16 | 0xFFFD},
		{timestampHostType, typmod{Temporal: &temporalTypmod{Precision: 3}}, 3},
		{timestamptzHostType, typmod{Temporal: &temporalTypmod{Precision: 0}}, 0},
		{timeHostType, typmod{Temporal: &temporalTypmod{Precision: 6}}, 6},
		{intervalHostType, typmod{Temporal: &temporalTypmod{Precision: 2}}, 2},
		{intervalHostType, typmod{Temporal: &temporalTypmod{Fields: 1, Precision: noTemporalPrecision}}, 1<<16 | 0xFFFF},
	}
	for _, c := range cases {
		got := c.e.typmodOf(c.tm)
		if got != c.v {
			t.Errorf("%s packs to %d, want %d", c.e.name, got, c.v)
			continue
		}
		back, ok := c.e.unpackTypmod(got)
		if !ok || !reflect.DeepEqual(back, c.tm) {
			t.Errorf("%s %d unpacks to %+v %v, want %+v", c.e.name, got, back, ok, c.tm)
		}
	}
	if _, ok := textHostType.unpackTypmod(0); ok {
		t.Errorf("text typmod 0 should be invalid")
	}
	if _, ok := timestampHostType.unpackTypmod(7); ok {
		t.Errorf("timestamp typmod 7 should be invalid")
	}
}

func TestSerializeIsDeterministic(t *testing.T) {
	db := pkTableDB(t)
	a, _ := db.toImage(goldenPageSize, 1)
	b, _ := db.toImage(goldenPageSize, 1)
	if !bytes.Equal(a, b) {
		t.Errorf("serializing the same database twice produced different bytes")
	}
}

func TestStatisticsSemanticCorruptionRejected(t *testing.T) {
	image := fixture(t, "statistics_table.jed")
	// The fresh table's column-0 summary: its key carries its kind, table and column, and its body
	// leads with the flags byte (distribution alone), then the four i64 counts. The body is found as
	// this core encodes it. Keep the page checksum valid so the reserved flag is rejected by the
	// statistics decoder rather than the CRC guard.
	loaded, err := loadEngine(append([]byte(nil), image...), NewEnvironment())
	if err != nil {
		t.Fatalf("load statistics_table.jed: %v", err)
	}
	snap := loaded.committed
	entries := statisticsColumnEntries(snap, sortedColumnStatistics{table: "fresh", column: 0, statistics: snap.statistics["fresh"][0]})
	pattern := catStatsBody(entries[0])
	if pattern[0] != 2 {
		t.Fatalf("the summary's flags byte is %#x, want distribution alone", pattern[0])
	}
	pattern = pattern[:1+32]
	if bytes.Count(image, pattern) != 1 {
		t.Fatal("expected one statistics summary pattern")
	}
	flags := bytes.Index(image, pattern)
	image[flags] = 0x80
	pageStart := flags / goldenPageSize * goldenPageSize
	covered := append([]byte(nil), image[pageStart:pageStart+12]...)
	covered = append(covered, image[pageStart+16:pageStart+goldenPageSize]...)
	binary.BigEndian.PutUint32(image[pageStart+12:pageStart+16], crc32IEEE(covered))
	_, err = loadEngine(image, NewEnvironment())
	if err == nil || err.(*EngineError).Code() != "XX001" {
		t.Fatalf("reserved statistics flag: want XX001, got %v", err)
	}
}

// refreshGoldenPageCRC recomputes the per-page CRC of the golden page holding byte offset at, so a
// semantic corruption is rejected by its decoder rather than the checksum guard.
func refreshGoldenPageCRC(image []byte, at int) {
	pageStart := at / goldenPageSize * goldenPageSize
	covered := append([]byte(nil), image[pageStart:pageStart+12]...)
	covered = append(covered, image[pageStart+16:pageStart+goldenPageSize]...)
	binary.BigEndian.PutUint32(image[pageStart+12:pageStart+16], crc32IEEE(covered))
}

// Loading view_table.jed restores the three views: their stored text and columns, and reading each
// one (spec/design/views.md §3/§4).
func TestViewGoldenReadsBack(t *testing.T) {
	loaded, err := loadEngine(fixture(t, "view_table.jed"), NewEnvironment())
	if err != nil {
		t.Fatalf("load view_table.jed: %v", err)
	}
	got := queryRows(t, loaded, "SELECT name, definition FROM jed_views ORDER BY name")
	want := [][]Value{
		{TextValue("n"), TextValue("select count ( * ) as c from t")},
		{TextValue("v"), TextValue(`select "t" . "a" , "t" . "b" from t where a > 0`)},
		{TextValue("w"), TextValue("select a from v")},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("jed_views = %v, want %v", got, want)
	}
	if got := queryRows(t, loaded, "SELECT x FROM w ORDER BY x"); !reflect.DeepEqual(got, [][]Value{{IntValue(1)}, {IntValue(2)}}) {
		t.Fatalf("SELECT x FROM w = %v", got)
	}
	if got := queryRows(t, loaded, "SELECT c FROM n"); !reflect.DeepEqual(got, [][]Value{{IntValue(2)}}) {
		t.Fatalf("SELECT c FROM n = %v", got)
	}
	got = queryRows(t, loaded, "SELECT name, check_option FROM jed_views ORDER BY name")
	want = [][]Value{
		{TextValue("n"), TextValue("NONE")},
		{TextValue("v"), TextValue("CASCADED")},
		{TextValue("w"), TextValue("LOCAL")},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("jed_views check_option = %v, want %v", got, want)
	}
}

// Loading matview_table.jed restores both materialized views: the rows, the populated state, the
// index, and the view over one (materialized-views.md §5).
func TestMatviewGoldenReadsBack(t *testing.T) {
	loaded, err := loadEngine(fixture(t, "matview_table.jed"), NewEnvironment())
	if err != nil {
		t.Fatalf("load matview_table.jed: %v", err)
	}
	got := queryRows(t, loaded, "SELECT name, definition, populated FROM jed_matviews ORDER BY name")
	want := [][]Value{
		{TextValue("mv"), TextValue("select a , b from t where a > 1"), BoolValue(true)},
		{TextValue("mz"), TextValue(`select "t" . "a" , "t" . "b" from t`), BoolValue(false)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("jed_matviews = %v, want %v", got, want)
	}
	if got := queryRows(t, loaded, "SELECT a FROM w ORDER BY a"); !reflect.DeepEqual(got, [][]Value{{IntValue(2)}, {IntValue(3)}}) {
		t.Fatalf("SELECT a FROM w = %v", got)
	}
	if code := paramErrCode(t, loaded, "SELECT * FROM mz"); code != "55000" {
		t.Fatalf("SELECT FROM mz: want 55000, got %s", code)
	}
	if got := queryRows(t, loaded, "SELECT name FROM jed_indexes WHERE table_name = 'mv'"); !reflect.DeepEqual(got, [][]Value{{TextValue("mv_a")}}) {
		t.Fatalf("jed_indexes for mv = %v", got)
	}
	run(t, loaded, "REFRESH MATERIALIZED VIEW mz")
	if got := queryRows(t, loaded, "SELECT count(*) FROM mz"); !reflect.DeepEqual(got, [][]Value{{IntValue(3)}}) {
		t.Fatalf("SELECT count(*) FROM mz = %v", got)
	}
}

// A view entry flagged populated but not materialized is corruption (XX001, format.md *A
// materialized view*).
func TestMatviewPopulatedWithoutMaterializedIsRejected(t *testing.T) {
	image := fixture(t, "matview_table.jed")
	// mz's entry ends with its definition, its one dependency (kind 0, "t", columns "a" and "b"),
	// check_option 0, and view_flags 4 (materialized, unpopulated).
	ends := []byte(`select "t" . "a" , "t" . "b" from t`)
	defAt := bytes.Index(image, ends)
	if defAt < 0 {
		t.Fatal("locate mz's definition")
	}
	flagsAt := defAt + len(ends) + 2 + 1 + 3 + 2 + 3 + 3 + 1
	if image[flagsAt] != 4 {
		t.Fatalf("unexpected view_flags byte %d", image[flagsAt])
	}
	image[flagsAt] = 8
	refreshGoldenPageCRC(image, flagsAt)
	_, err := loadEngine(image, NewEnvironment())
	if err == nil || err.(*EngineError).Code() != "XX001" {
		t.Fatalf("a populated view that is not materialized: want XX001, got %v", err)
	}
}

// Loading view_options_table.jed restores the defaults, options, and the long view (views.md §16).
func TestViewOptionsGoldenReadsBack(t *testing.T) {
	loaded, err := loadEngine(fixture(t, "view_options_table.jed"), NewEnvironment())
	if err != nil {
		t.Fatalf("load view_options_table.jed: %v", err)
	}
	got := queryRows(t, loaded, "SELECT name, security_barrier, security_invoker FROM jed_views ORDER BY name")
	want := [][]Value{
		{TextValue("d"), BoolValue(true), BoolValue(true)},
		{TextValue("long_v"), BoolValue(false), BoolValue(false)},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("jed_views options = %v, want %v", got, want)
	}
	got = queryRows(t, loaded, "SELECT name, column_default FROM jed_columns WHERE table_name = 'd' ORDER BY ordinal")
	want = [][]Value{
		{TextValue("a"), TextValue("1 + 1")},
		{TextValue("b"), TextValue("'z'")},
		{TextValue("n"), NullValue()},
		{TextValue("x"), NullValue()},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("jed_columns defaults = %v, want %v", got, want)
	}
	if got := queryRows(t, loaded, "SELECT c30 FROM long_v"); !reflect.DeepEqual(got, [][]Value{{IntValue(30)}}) {
		t.Fatalf("SELECT c30 FROM long_v = %v", got)
	}
}

// A view entry's check_option byte outside 0–2 is corruption (XX001, format.md *View entry*).
func TestViewUnknownCheckOptionIsRejected(t *testing.T) {
	image := fixture(t, "view_table.jed")
	// View n's entry ends with its one dependency (kind 0, "t", zero columns), then check_option 0.
	def := []byte("select count ( * ) as c from t")
	defAt := bytes.Index(image, def)
	if defAt < 0 {
		t.Fatal("locate view n's definition")
	}
	optionAt := defAt + len(def) + 2 + 6 // after dep_count and the dependency
	if image[optionAt] != 0 {
		t.Fatalf("unexpected check_option byte %d", image[optionAt])
	}
	image[optionAt] = 3
	refreshGoldenPageCRC(image, optionAt)
	_, err := loadEngine(image, NewEnvironment())
	if err == nil || err.(*EngineError).Code() != "XX001" {
		t.Fatalf("unknown view check option: want XX001, got %v", err)
	}
}

// A stored view definition this binary cannot parse is not corruption: the load keeps the view,
// unparsed, and only a use of it is XX003 (spec/design/unparsable-definitions.md §3.1).
func TestViewUnparsableDefinitionLoads(t *testing.T) {
	image := fixture(t, "view_table.jed")
	// Replace the `a` in view w's `select a from v` with `(`, keeping its length, so the definition
	// no longer parses.
	at := bytes.Index(image, []byte("select a from v"))
	if at < 0 {
		t.Fatal("locate view w's definition")
	}
	image[at+7] = '('
	refreshGoldenPageCRC(image, at)
	loaded, err := loadEngine(image, NewEnvironment())
	if err != nil {
		t.Fatalf("an unparsable view definition must load: %v", err)
	}
	if code := paramErrCode(t, loaded, "SELECT x FROM w"); code != "XX003" {
		t.Fatalf("SELECT FROM w: want XX003, got %s", code)
	}
	if got := queryRows(t, loaded, "SELECT c FROM n"); !reflect.DeepEqual(got, [][]Value{{IntValue(2)}}) {
		t.Fatalf("SELECT c FROM n = %v", got)
	}
}

// The unparsable-definitions fixture loads, and serializing what was loaded reproduces it byte for
// byte: an unparsed object's text, and the rest of its entry, are written back unchanged
// (spec/design/unparsable-definitions.md §2).
func TestUnparsableDefinitionsRoundTrip(t *testing.T) {
	for _, name := range []string{"unparsable_definitions.jed", "unparsable_gist_expression.jed"} {
		image := fixture(t, name)
		loaded, err := loadEngine(image, NewEnvironment())
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		again, err := loaded.toImage(goldenPageSize, 1)
		if err != nil {
			t.Fatalf("%s ToImage: %v", name, err)
		}
		if !bytes.Equal(again, image) {
			t.Fatalf("%s: re-serialized image differs from the fixture (%d vs %d bytes)", name, len(again), len(image))
		}
		if name == "unparsable_definitions.jed" {
			view := loaded.readSnap().view("u")
			if view == nil || !view.Unparsed || view.Definition != "select id , v from t where v is future syntax" {
				t.Fatalf("view u = %+v", view)
			}
		}
	}
}

// A dependency on a missing table is corruption (XX001): the loader checks every dependency names an
// existing relation of its kind (format.md *View entry*).
func TestViewDanglingDependencyIsRejected(t *testing.T) {
	image := fixture(t, "view_table.jed")
	// View n's dependency entry: kind 0, name "t" (u16 1), zero columns. Rename the dependency to "u"
	// (no such table).
	def := []byte("select count ( * ) as c from t")
	defAt := bytes.Index(image, def)
	if defAt < 0 {
		t.Fatal("locate view n's definition")
	}
	depAt := defAt + len(def) + 2 // after the u16 dep_count
	pattern := []byte{0, 0, 1, 't', 0, 0}
	if !bytes.Equal(image[depAt:depAt+len(pattern)], pattern) {
		t.Fatalf("unexpected dependency bytes %v", image[depAt:depAt+len(pattern)])
	}
	image[depAt+3] = 'u'
	refreshGoldenPageCRC(image, depAt)
	_, err := loadEngine(image, NewEnvironment())
	if err == nil || err.(*EngineError).Code() != "XX001" {
		t.Fatalf("dangling view dependency: want XX001, got %v", err)
	}
}

func exactStoreCount(t *testing.T, store *tableStore) int64 {
	t.Helper()
	n, known := store.Count()
	if !known {
		t.Fatal("expected an exact table row count")
	}
	return n
}

func TestPersistedRowCountTracksDMLAndRollback(t *testing.T) {
	loaded, err := loadEngine(fixture(t, "row_count_table.jed"), NewEnvironment())
	if err != nil {
		t.Fatal(err)
	}
	count := func() int64 { return exactStoreCount(t, loaded.lkpStore("t")) }
	if got := count(); got != 3 {
		t.Fatalf("v28 catalog count = %d, want 3", got)
	}
	run(t, loaded, "INSERT INTO t VALUES (4)")
	if got := count(); got != 4 {
		t.Fatalf("count after insert = %d, want 4", got)
	}
	run(t, loaded, "UPDATE t SET id = 40 WHERE id = 4")
	if got := count(); got != 4 {
		t.Fatalf("count after primary-key update = %d, want 4", got)
	}
	if _, err := queryOutcome(loaded, "INSERT INTO t VALUES (40)", nil); err == nil {
		t.Fatal("expected duplicate-key insert to fail")
	}
	if got := count(); got != 4 {
		t.Fatalf("count after failed statement = %d, want 4", got)
	}
	run(t, loaded, "DELETE FROM t WHERE id = 40")
	if got := count(); got != 3 {
		t.Fatalf("count after delete = %d, want 3", got)
	}

	run(t, loaded, "BEGIN READ WRITE")
	run(t, loaded, "INSERT INTO t VALUES (5)")
	if got := count(); got != 4 {
		t.Fatalf("working count = %d, want 4", got)
	}
	run(t, loaded, "ROLLBACK")
	if got := count(); got != 3 {
		t.Fatalf("count after rollback = %d, want 3", got)
	}

	run(t, loaded, "CREATE TEMP TABLE tt (id i32 PRIMARY KEY)")
	run(t, loaded, "INSERT INTO tt VALUES (1), (2)")
	if got := exactStoreCount(t, loaded.lkpStore("tt")); got != 2 {
		t.Fatalf("temp count = %d, want 2", got)
	}
	run(t, loaded, "BEGIN READ WRITE")
	run(t, loaded, "INSERT INTO tt VALUES (3)")
	if got := exactStoreCount(t, loaded.lkpStore("tt")); got != 3 {
		t.Fatalf("temp working count = %d, want 3", got)
	}
	run(t, loaded, "ROLLBACK")
	if got := exactStoreCount(t, loaded.lkpStore("tt")); got != 2 {
		t.Fatalf("temp count after rollback = %d, want 2", got)
	}

	image, err := loaded.toImage(goldenPageSize, 2)
	if err != nil {
		t.Fatal(err)
	}
	reopened, err := loadEngine(image, NewEnvironment())
	if err != nil {
		t.Fatal(err)
	}
	if got := exactStoreCount(t, reopened.lkpStore("t")); got != 3 {
		t.Fatalf("count after second reopen = %d, want 3", got)
	}
	run(t, reopened, "DELETE FROM t")
	if got := exactStoreCount(t, reopened.lkpStore("t")); got != 0 {
		t.Fatalf("count after delete-to-zero = %d, want 0", got)
	}
	zeroImage, err := reopened.toImage(goldenPageSize, 3)
	if err != nil {
		t.Fatal(err)
	}
	zero, err := loadEngine(zeroImage, NewEnvironment())
	if err != nil {
		t.Fatal(err)
	}
	if got := exactStoreCount(t, zero.lkpStore("t")); got != 0 {
		t.Fatalf("zero count after reopen = %d, want 0", got)
	}
}

func TestTableRowCountInvariantsAreRejected(t *testing.T) {
	// A table state entry's body: root_data_page u32, then row_count i64 (format.md *Table state
	// entry*).
	valid := catStateBody(plainRef(2), 3, nil, plainCap(8192))
	if st, err := decodeCatState(valid, plainCap(8192)); err != nil || st.rowCount != 3 || st.root.page != 2 {
		t.Fatalf("a valid state body: %+v, %v", st, err)
	}

	rootWithZeroCount := append([]byte(nil), valid...)
	binary.BigEndian.PutUint64(rootWithZeroCount[4:], 0)
	if _, err := decodeCatState(rootWithZeroCount, plainCap(8192)); err == nil {
		t.Fatal("expected root/nonzero-count mismatch to be rejected")
	} else if ee, ok := err.(*EngineError); !ok || ee.Code() != "XX001" {
		t.Fatalf("expected XX001, got %v", err)
	}

	negativeCount := append([]byte(nil), valid...)
	binary.BigEndian.PutUint64(negativeCount[4:], ^uint64(0))
	if _, err := decodeCatState(negativeCount, plainCap(8192)); err == nil {
		t.Fatal("expected negative row count to be rejected")
	} else if ee, ok := err.(*EngineError); !ok || ee.Code() != "XX001" {
		t.Fatalf("expected XX001, got %v", err)
	}

	// A body that ends inside an index root has the wrong length.
	if _, err := decodeCatState(append(append([]byte(nil), valid...), 0, 0), plainCap(8192)); err == nil {
		t.Fatal("expected a state body of the wrong length to be rejected")
	}
}

func TestCorruptImageIsRejected(t *testing.T) {
	db := pkTableDB(t)
	image, _ := db.toImage(goldenPageSize, 1)
	image[0] ^= 0xFF              // smash slot 0 magic
	image[goldenPageSize] ^= 0xFF // smash slot 1 magic
	if _, err := loadEngine(image, NewEnvironment()); err == nil {
		t.Errorf("expected a data_corrupted error")
	} else if ee, ok := err.(*EngineError); !ok || ee.Code() != "XX001" {
		t.Errorf("expected XX001, got %v", err)
	}
}

// goldenComparableRows replaces each jsonb value with its canonical text (jsonbOut) so the read-back
// comparison is over the document, not the Go slice representation: a decoded `{}` holds an empty
// member slice where a parsed one holds nil — the same document.
func goldenComparableRows(rows []storedRow) [][]any {
	out := make([][]any, len(rows))
	for i, row := range rows {
		out[i] = make([]any, len(row))
		for j, v := range row {
			if v.kind == ValJSONB {
				out[i][j] = "jsonb:" + jsonbOut(v.jsonb())
			} else {
				out[i][j] = v
			}
		}
	}
	return out
}

// goldenEnv is the environment every golden is built and read under: jed's pinned Unicode bundle (the
// unicode-collated goldens), tz bundle (the timezone-index golden) and the cents host type and
// function (operator_table.jed's cast).
func goldenEnv() *Environment { return testEnv("unicode", "tz", "cents") }

// moodEntry is the `mood` enum-type entry body in enum_table.jed (format.md *Enum-type entry*):
// label_count u32 = 4, then each label (u8 length + UTF-8) with its sort key (u8 length + bytes), in
// sort-key order — sad 80, meh 80 80, ok 81, happy 82.
var moodEntry = []byte("\x00\x00\x00\x04\x03sad\x01\x80\x03meh\x02\x80\x80\x02ok\x01\x81\x05happy\x01\x82")

// patchedEnumImage is enum_table.jed with patch applied to the bytes of its mood entry (offsets
// relative to moodEntry) and the page checksum refreshed.
func patchedEnumImage(t *testing.T, patch map[int]byte) []byte {
	t.Helper()
	image := fixture(t, "enum_table.jed")
	at := bytes.Index(image, moodEntry)
	if at < 0 {
		t.Fatal("locate the mood enum entry")
	}
	for offset, b := range patch {
		image[at+offset] = b
	}
	refreshGoldenPageCRC(image, at)
	return image
}

// A corrupt enum-type entry is XX001 at load (format.md *Enum-type entry*): sort keys not strictly
// ascending, a malformed sort key, a repeated label, and bytes after the last label.
func TestEnumEntryCorruptionIsRejected(t *testing.T) {
	cases := []struct {
		what  string
		patch map[int]byte
	}{
		{"unordered enum sort keys", map[int]byte{21: 0x7f}},               // ok 81 → 7f, below meh's 80 80
		{"a malformed enum sort key", map[int]byte{29: 0x01}},              // happy 82 → 01: never a last byte
		{"a repeated enum label", map[int]byte{11: 's', 12: 'a', 13: 'd'}}, // meh → sad
		{"trailing enum entry bytes", map[int]byte{3: 3}},                  // label_count 4 → 3
	}
	for _, c := range cases {
		_, err := loadEngine(patchedEnumImage(t, c.patch), NewEnvironment())
		var ee *EngineError
		if err == nil || !asEngineError(err, &ee) || ee.Code() != "XX001" {
			t.Fatalf("%s: want XX001, got %v", c.what, err)
		}
		t.Logf("%s: %v", c.what, err)
	}
	// The unpatched fixture still loads, so each rejection is the patch's doing.
	if _, err := loadEngine(patchedEnumImage(t, nil), NewEnvironment()); err != nil {
		t.Fatalf("unpatched enum_table.jed: %v", err)
	}
}

// patchedDomainImage is domain_table.jed with the bytes find (located once) patched at the patch
// offsets relative to it, and the page checksum refreshed.
func patchedDomainImage(t *testing.T, find []byte, patch map[int]byte) []byte {
	t.Helper()
	image := fixture(t, "domain_table.jed")
	at := bytes.Index(image, find)
	if at < 0 {
		t.Fatal("locate the patched bytes")
	}
	for offset, b := range patch {
		image[at+offset] = b
	}
	refreshGoldenPageCRC(image, at)
	return image
}

// posintEntry is the posint domain entry body (format.md *Domain entry*): base i32 (a v74 type
// reference: code 26, directory index 0, typmod −1), flags 0, one check posint_check (flags 0, text
// `value > 0`); smallEntryHead the small entry's head (base domain posint, flags not_null + default);
// idColumn column id's entry (code 22, not_null, small).
var (
	posintEntry    = []byte("\x1a\x00\x00\xff\xff\xff\xff\x00\x00\x01\x00\x0cposint_check\x00\x00\x09value > 0")
	smallEntryHead = []byte("\x16\x00\x06posint\x03\x00\x0esmall_not_null")
	idColumn       = []byte("\x02id\x16\x02\x00\x05small")
)

// A corrupt domain entry, or a type code 22 that names no domain, is XX001 at load (format.md
// *Domain entry*).
func TestDomainEntryCorruptionIsRejected(t *testing.T) {
	cases := []struct {
		what  string
		find  []byte
		patch map[int]byte
	}{
		{"a reserved domain flag", posintEntry, map[int]byte{7: 0x08}},
		{"a reserved domain check flag", posintEntry, map[int]byte{24: 0x02}},
		{"an unknown domain base type code", posintEntry, map[int]byte{0: 0x63}},
		{"a retired domain base type code", posintEntry, map[int]byte{0: 0x02}},
		{"a domain base reference past the directory", posintEntry, map[int]byte{1: 0x7f}},
		{"a typmod on a type that takes none", posintEntry, map[int]byte{3: 0, 4: 0, 5: 0, 6: 0x05}},
		{"a domain base naming no domain", smallEntryHead, map[int]byte{8: 'x'}},
		{"a column type code 22 naming no domain", idColumn, map[int]byte{7: 'x'}},
	}
	for _, c := range cases {
		_, err := loadEngine(patchedDomainImage(t, c.find, c.patch), NewEnvironment())
		var ee *EngineError
		if err == nil || !asEngineError(err, &ee) || ee.Code() != "XX001" {
			t.Fatalf("%s: want XX001, got %v", c.what, err)
		}
	}
	// The unpatched fixture still loads, so each rejection is the patch's doing.
	if _, err := loadEngine(patchedDomainImage(t, posintEntry, nil), NewEnvironment()); err != nil {
		t.Fatalf("unpatched domain_table.jed: %v", err)
	}
}

// A stored enum value whose sort key names no label of its type is XX001 when it is read
// (format.md *Value codec*, enum): happy's key moves from 82 to 83, a well-formed key no stored
// value has, so the rows that stored 82 now name nothing. The entry itself is valid, so the load
// succeeds.
func TestEnumValueWithUnknownSortKeyIsRejected(t *testing.T) {
	loaded, err := loadEngine(patchedEnumImage(t, map[int]byte{29: 0x83}), NewEnvironment())
	if err != nil {
		t.Fatalf("a well-formed enum entry must load: %v", err)
	}
	if code := paramErrCode(t, loaded, "SELECT m, ms, note, d FROM t"); code != "XX001" {
		t.Fatalf("stored enum value naming no label: want XX001, got %s", code)
	}
}

// patchedBpcharImage is bpchar_table.jed with the bytes at pattern replaced by replacement and the
// page checksum refreshed.
func patchedBpcharImage(t *testing.T, pattern, replacement []byte) []byte {
	t.Helper()
	if len(pattern) != len(replacement) {
		t.Fatal("a patch keeps the length")
	}
	image := fixture(t, "bpchar_table.jed")
	at := bytes.Index(image, pattern)
	if at < 0 {
		t.Fatal("locate the patched bytes")
	}
	copy(image[at:], replacement)
	refreshGoldenPageCRC(image, at)
	return image
}

// A corrupt bpchar entry is XX001 (format.md v60, v74): a column or composite field whose type
// reference becomes the retired code 23 (bpchar's code before v74) or 25 (the retired host descriptor)
// fails the load, and a stored bpchar value that is not UTF-8 fails the read, as a text value does.
func TestBpcharEntryCorruptionIsRejected(t *testing.T) {
	cases := []struct {
		pattern, replacement []byte
		what                 string
	}{
		{[]byte("\x00\x01b\x1a"), []byte("\x00\x01b\x19"), "a column type code 25"},
		{[]byte("\x00\x01b\x1a"), []byte("\x00\x01b\x17"), "a column type code 23"},
		{[]byte("\x00\x01f\x1a"), []byte("\x00\x01f\x19"), "a field type code 25"},
	}
	for _, c := range cases {
		_, err := loadEngine(patchedBpcharImage(t, c.pattern, c.replacement), goldenEnv())
		var ee *EngineError
		if err == nil || !asEngineError(err, &ee) || ee.Code() != "XX001" {
			t.Fatalf("%s: want XX001, got %v", c.what, err)
		}
	}
	loaded, err := loadEngine(patchedBpcharImage(t, []byte("free"), []byte("\xffree")), goldenEnv())
	if err != nil {
		t.Fatalf("the catalog is intact: %v", err)
	}
	if code := paramErrCode(t, loaded, "SELECT b FROM t"); code != "XX001" {
		t.Fatalf("a non-UTF-8 bpchar value: want XX001, got %s", code)
	}
	// The unpatched fixture loads and reads, so each rejection is the patch's doing.
	intact, err := loadEngine(fixture(t, "bpchar_table.jed"), goldenEnv())
	if err != nil {
		t.Fatalf("the unpatched fixture must load: %v", err)
	}
	if _, err := queryOutcome(intact, "SELECT b FROM t", nil); err != nil {
		t.Fatalf("the unpatched fixture must read: %v", err)
	}
}

// A corrupt time entry is XX001 (format.md v66, v74): column a's reference code 26 becomes the
// retired 24 (time's code before v74), or its typmod 3 becomes 7, and fails the load; the unpatched
// fixture (the same pattern written back unchanged) loads.
func TestTimeEntryCorruptionIsRejected(t *testing.T) {
	// column `a time(3)`: name, code 26, flags 0, directory index 0, typmod 3.
	a := []byte("\x00\x01a\x1a\x00\x00\x01\x00\x00\x00\x03")
	cases := []struct {
		pattern, replacement []byte
		what                 string
	}{
		{a, []byte("\x00\x01a\x18\x00\x00\x01\x00\x00\x00\x03"), "a column type code 24"},
		{a, []byte("\x00\x01a\x1a\x00\x00\x01\x00\x00\x00\x07"), "a time precision above 6"},
		{a, a, "the unpatched fixture"},
	}
	for _, c := range cases {
		image := fixture(t, "time_table.jed")
		at := bytes.Index(image, c.pattern)
		if at < 0 {
			t.Fatalf("%s: locate the column entry", c.what)
		}
		copy(image[at:], c.replacement)
		refreshGoldenPageCRC(image, at)
		_, err := loadEngine(image, goldenEnv())
		if bytes.Equal(c.pattern, c.replacement) {
			if err != nil {
				t.Fatalf("%s must load: %v", c.what, err)
			}
			continue
		}
		var ee *EngineError
		if err == nil || !asEngineError(err, &ee) || ee.Code() != "XX001" {
			t.Fatalf("%s: want XX001, got %v", c.what, err)
		}
	}
}

// A partial GiST index that no exclusion names is legal from v65 (gist.md §5.1), but a partial index
// of any other non-btree kind stays XX001: gist_followon_table.jed's partial t_span_live with its index
// kind patched from GiST (2) to GIN (1) fails the load. The unpatched fixture loads and serves the
// partial read.
func TestGistFollowonEntryCorruptionIsRejected(t *testing.T) {
	// name t_span_live, one key (column 2), flags bit1 has_predicate, kind 2 (GiST). From v74 the
	// golden's table entry is long enough to be stored compressed, so the patch goes into the same
	// catalog written at a page size that keeps it inline.
	const ps = 4096
	pattern := []byte("t_span_live\x00\x01\x00\x02\x02\x02")
	image, err := gistFollowonTableDB(t).toImage(ps, 1)
	if err != nil {
		t.Fatal(err)
	}
	at := bytes.Index(image, pattern)
	if at < 0 {
		t.Fatal("locate the index entry")
	}
	image[at+len(pattern)-1] = 0x01
	pageStart := at / ps * ps
	covered := append(append([]byte(nil), image[pageStart:pageStart+12]...), image[pageStart+16:pageStart+ps]...)
	binary.BigEndian.PutUint32(image[pageStart+12:pageStart+16], crc32IEEE(covered))
	_, err = loadEngine(image, goldenEnv())
	var ee *EngineError
	if err == nil || !asEngineError(err, &ee) || ee.Code() != "XX001" {
		t.Fatalf("a partial GIN index: want XX001, got %v", err)
	}
	intact, err := loadEngine(fixture(t, "gist_followon_table.jed"), goldenEnv())
	if err != nil {
		t.Fatalf("the unpatched fixture must load: %v", err)
	}
	out, err := queryOutcome(intact, "SELECT id FROM t WHERE live AND span && int4range(2,6) ORDER BY id", nil)
	if err != nil {
		t.Fatalf("the unpatched fixture must read: %v", err)
	}
	if len(out.Rows) != 1 || len(out.Rows[0]) != 1 || out.Rows[0][0].String() != "1" {
		t.Fatalf("the partial read: got %v", out.Rows)
	}
}

// patchedArrayTypmodImage is array_typmod_table.jed with the bytes at pattern (a unique run inside a
// catalog entry) replaced by replacement and the page checksum refreshed.
func patchedArrayTypmodImage(t *testing.T, pattern, replacement []byte) []byte {
	t.Helper()
	if len(pattern) != len(replacement) {
		t.Fatal("a patch keeps the length")
	}
	image := fixture(t, "array_typmod_table.jed")
	at := bytes.Index(image, pattern)
	if at < 0 {
		t.Fatal("locate the element descriptor")
	}
	copy(image[at:], replacement)
	refreshGoldenPageCRC(image, at)
	return image
}

// An array element reference whose typmod is not one its preloaded type packs is XX001 at load
// (format.md v59, v74 *Type reference*): a decimal precision above 1000 or an i16 scale outside ±1000
// (v61), a timestamp precision above 6, an unknown interval qualifier, a precision on a qualifier
// without SECOND, a typmod below −1 — on a column, and on a composite's array field — and the retired
// scalar element codes.
func TestArrayElementTypmodCorruptionIsRejected(t *testing.T) {
	// Column `n decimal(5,2)[]`: name, code 15, flags, element reference code 26, index 0, typmod 5<<16|2.
	n := []byte("\x00\x01n\x0f\x00\x1a\x00\x00\x00\x05\x00\x02")
	// Column `ts timestamp(2)[]`: element reference index 4, typmod 2.
	ts := []byte("\x00\x02ts\x0f\x00\x1a\x00\x04\x00\x00\x00\x02")
	// Column `iv interval day to second(1)[]`: element reference index 2, typmod 10<<16|1.
	iv := []byte("\x00\x02iv\x0f\x00\x1a\x00\x02\x00\x0a\x00\x01")
	cases := []struct {
		pattern, replacement []byte
		what                 string
	}{
		{n, []byte("\x00\x01n\x0f\x00\x1a\x00\x00\x03\xe9\x00\x02"), "a decimal element precision above 1000"},
		{n, []byte("\x00\x01n\x0f\x00\x1a\x00\x00\x00\x05\x03\xe9"), "a decimal element scale above 1000"},
		{n, []byte("\x00\x01n\x0f\x00\x1a\x00\x00\x00\x05\xfc\x17"), "a decimal element scale below -1000"},
		{n, []byte("\x00\x01n\x0f\x00\x1a\x00\x00\xff\xff\xff\xfe"), "a typmod below -1"},
		{n, []byte("\x00\x01n\x0f\x00\x06\x00\x00\x00\x05\x00\x02"), "a retired element type code 6"},
		{ts, []byte("\x00\x02ts\x0f\x00\x1a\x00\x04\x00\x00\x00\x07"), "a timestamp element precision above 6"},
		{iv, []byte("\x00\x02iv\x0f\x00\x1a\x00\x02\x00\x0e\x00\x01"), "an unknown interval element qualifier"},
		{iv, []byte("\x00\x02iv\x0f\x00\x1a\x00\x02\x00\x01\x00\x01"), "an interval element precision without SECOND"},
		// Composite field `xs decimal(4,1)[]`: code 15, element reference index 0, typmod 4<<16|1, flags.
		{[]byte("\x00\x02xs\x0f\x1a\x00\x00\x00\x04\x00\x01\x00"), []byte("\x00\x02xs\x0f\x1a\x00\x00\x00\x04\xfc\x17\x00"), "a composite array field's element scale below -1000"},
	}
	for _, c := range cases {
		_, err := loadEngine(patchedArrayTypmodImage(t, c.pattern, c.replacement), goldenEnv())
		if err == nil {
			t.Fatalf("%s must be rejected", c.what)
		}
		if ee, ok := err.(*EngineError); !ok || ee.Code() != "XX001" {
			t.Fatalf("%s: want XX001, got %v", c.what, err)
		}
	}
	// The unpatched fixture loads, so each rejection is the patch's doing.
	if _, err := loadEngine(patchedArrayTypmodImage(t, n, n), goldenEnv()); err != nil {
		t.Fatalf("the unpatched fixture must load: %v", err)
	}
}

// A type directory entry no reference uses is XX001 at load (format.md v74 *Type directory entry*;
// layout-classes.md §13.8 item 2). type_directory_table.jed's column `sc scaled` is the only
// reference to `scaled` (index 4: bpchar, decimal, i32, interval, scaled, …); pointing it at `i32`
// (index 2, which takes no typmod either) leaves the `scaled` entry unused.
func TestTypeDirectoryUnusedEntryIsRejected(t *testing.T) {
	const pageSize = 1024 // hostLayoutsGoldenPageSize
	image := fixture(t, "type_directory_table.jed")
	pattern := []byte("\x00\x02sc\x1a\x00\x00\x04\xff\xff\xff\xff")
	at := bytes.Index(image, pattern)
	if at < 0 || bytes.Index(image[at+1:], pattern) >= 0 {
		t.Fatal("locate the one `sc` column reference")
	}
	image[at+7] = 0x02
	pageStart := at / pageSize * pageSize
	covered := append([]byte(nil), image[pageStart:pageStart+12]...)
	covered = append(covered, image[pageStart+16:pageStart+pageSize]...)
	binary.BigEndian.PutUint32(image[pageStart+12:pageStart+16], crc32IEEE(covered))
	_, err := loadEngine(image, goldenEnv())
	if ee, ok := err.(*EngineError); !ok || ee.Code() != "XX001" {
		t.Fatalf("an unused directory entry: want XX001, got %v", err)
	}
	if !strings.Contains(err.Error(), "scaled") {
		t.Fatalf("the error names the entry: %v", err)
	}
}
