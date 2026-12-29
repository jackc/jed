//! Golden-file cross-core test (CLAUDE.md §8). The load-bearing honesty test for the
//! on-disk format: each core must (a) READ a checked-in golden into the expected
//! catalog + rows, and (b) WRITE the same logical database to bytes equal to the
//! golden EXACTLY. Because the format is deterministic, this gives
//! `rust-bytes == golden == go-bytes`, so each core can read the other's output
//! without any live cross-process exchange. Goldens are authored at page_size 256 by
//! spec/fileformat/verify.rb (the independent reference).

use jed::types::ScalarType;
use jed::value::Value;
use jed::{Database, MemoryOptions, Session, SessionOptions};

use std::path::PathBuf;

/// The page size the goldens are authored at (small, so the hex stays reviewable).
const GOLDEN_PAGE_SIZE: u32 = 256;

/// A plaintext golden's page size: [`GOLDEN_PAGE_SIZE`] but for `multiway_split.jed`, whose edited
/// leaves must hold 32 values stored whole beside enough rows (spec/fileformat/verify.rb).
fn golden_page_size_of(name: &str) -> u32 {
    match name {
        "multiway_split.jed" => 512,
        // Its 16-byte slots and 39-digit decimals make rows wider than a 256-byte page admits.
        "decimal_wide_table.jed" => 1024,
        _ => GOLDEN_PAGE_SIZE,
    }
}

/// A function that builds one of the sample databases the goldens correspond to.
type Builder = fn() -> Session;

fn fixture(name: &str) -> Vec<u8> {
    let path = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/fileformat/fixtures")
        .join(name);
    std::fs::read(&path).unwrap_or_else(|e| panic!("read {}: {e}", path.display()))
}

fn refresh_test_page_crc(image: &mut [u8], page_start: usize) {
    refresh_page_crc_at(image, page_start, GOLDEN_PAGE_SIZE as usize);
}

/// Recompute the CRC of the `page_size`-byte page at `page_start`.
fn refresh_page_crc_at(image: &mut [u8], page_start: usize, page_size: usize) {
    let mut crc = 0xffff_ffffu32;
    for byte in image[page_start..page_start + 12]
        .iter()
        .chain(image[page_start + 16..page_start + page_size].iter())
    {
        crc ^= u32::from(*byte);
        for _ in 0..8 {
            crc = if crc & 1 != 0 {
                (crc >> 1) ^ 0xedb8_8320
            } else {
                crc >> 1
            };
        }
    }
    image[page_start + 12..page_start + 16].copy_from_slice(&(!crc).to_be_bytes());
}

/// The environment every golden is built and read in: jed's pinned production `JUCD` bundle, so the
/// `unicode`-collated goldens build (set_default_collation / COLLATE) and read back (the file's
/// reference entry resolves its table from a loaded bundle — collation.md §4/§9, slice 3c); the
/// pinned `JTZ` bundle for the timezone-dependent index golden; the `geo_hash` host function for
/// the host-function dependency goldens; and the int64-class host type `cents` with the host function
/// `cent_val(cents) → i64` backing `operator_table.jed`'s cast.
pub(crate) fn golden_env() -> jed::Environment {
    static ENV: std::sync::OnceLock<jed::Environment> = std::sync::OnceLock::new();
    ENV.get_or_init(|| golden_env_with(true)).clone()
}

/// `golden_env`, with the `cents` type but no `cent_val` when `cent_val` is unset.
fn golden_env_with(cent_val: bool) -> jed::Environment {
    let path = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/collation/fixtures/unicode.jucd");
    let bytes = std::fs::read(&path).unwrap_or_else(|e| panic!("read {}: {e}", path.display()));
    let cents = jed::HostType::new_int(
        "cents",
        "jed.test/cents",
        jed::HostIntClass::Int64,
        |s: &str| {
            s.parse::<i64>().map_err(|_| {
                jed::EngineError::new(
                    jed::SqlState::InvalidTextRepresentation,
                    format!("invalid input syntax for type cents: \"{s}\""),
                )
            })
        },
        |v: i64| v.to_string(),
    );
    let mut b = jed::Environment::builder()
        .load_unicode_data(&bytes)
        .expect("load unicode.jucd")
        .load_time_zone_data(include_bytes!("../../../spec/tz/fixtures/tzdata.jtz"))
        .expect("load tzdata.jtz")
        .register_function(geo_hash_golden_function())
        .expect("register geo_hash")
        .register_type(cents)
        .expect("register cents");
    if cent_val {
        let f = jed::HostFunction::new(
            "cent_val",
            vec!["cents"],
            "i64",
            |_ctx: &mut jed::HostContext<'_>, args: &[Value]| {
                Ok(Value::Int(args[0].as_host_int().unwrap_or_default()))
            },
        )
        .volatility(jed::Volatility::Immutable)
        .component_id("jed.test/cent_val");
        b = b.register_function(f).expect("register cent_val");
    }
    b.build()
}

fn run(db: &mut Session, sql: &str) {
    db.query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()));
}

/// `CREATE TABLE t (id i32 PRIMARY KEY, v i16)` with 20 rows (id 3 has a NULL
/// value) — enough rows to span more than one data page at page_size 256.
fn pk_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, v i16)");
    for i in 1..=20i64 {
        let v = if i == 3 {
            "NULL".to_string()
        } else {
            (i * 10).to_string()
        };
        run(&mut db, &format!("INSERT INTO t VALUES ({i}, {v})"));
    }
    db
}

fn one_table_empty_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, v i16)");
    db
}

fn row_count_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY)");
    run(&mut db, "INSERT INTO t VALUES (1), (2), (3)");
    db
}

fn statistics_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE fresh (id i32 PRIMARY KEY, v text)");
    run(&mut db, "CREATE TABLE stale (id i32 PRIMARY KEY, v text)");
    run(
        &mut db,
        "INSERT INTO fresh VALUES (1, 'a'), (2, 'a'), (3, 'b'), (4, NULL)",
    );
    run(
        &mut db,
        "INSERT INTO stale VALUES (1, 'x'), (2, 'x'), (3, NULL)",
    );
    run(&mut db, "ANALYZE fresh");
    run(&mut db, "ANALYZE stale");
    run(&mut db, "INSERT INTO stale VALUES (4, 'y')");
    db
}

/// Statistics over a fixed-width `numeric(6,2)` column (format.md v51): the leaf holds 4-byte slots,
/// the statistics entries the self-describing decimal codec. Must match verify.rb's
/// STATISTICS_DECIMAL_TABLE.
fn statistics_decimal_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, amt numeric(6,2))",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES (1, 1.50), (2, 1.50), (3, 2.25), (4, NULL)",
    );
    run(&mut db, "ANALYZE t");
    db
}

/// v42 GIN term statistics (statistics.md §4.5): `ANALYZE t (tags, doc)` over 105 rows whose tags
/// truncate to the 100-term list and whose four documents give key and value terms. Must match
/// verify.rb's STATISTICS_TERMS_TABLE.
fn statistics_terms_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, tags i32[], doc jsonb)",
    );
    run(
        &mut db,
        "INSERT INTO t SELECT g::i32, ARRAY[g::i32, 0::i32], CASE g \
         WHEN 1 THEN '{\"a\": 1, \"b\": [true, \"x\"]}'::jsonb WHEN 2 THEN '{\"a\": 2}'::jsonb \
         WHEN 3 THEN '[1, \"a\"]'::jsonb WHEN 4 THEN '\"s\"'::jsonb END \
         FROM generate_series(1, 105) AS g",
    );
    run(&mut db, "ANALYZE t (tags, doc)");
    db
}

/// A table with a COMPOSITE primary key (constraints.md §3) — the stored key is the
/// concatenation of the members' encodings (4-byte i32 ‖ 2-byte i16, encoding.md §2.3).
/// Rows insert in ascending tuple order (the tree shape is order-sensitive), with a negative
/// first component and first-component ties broken by the second.
fn composite_pk_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (a i32, b i16, v i16, PRIMARY KEY (a, b))",
    );
    for (a, b, v) in [
        (-2, 5, 10),
        (1, 1, 20),
        (1, 2, 30),
        (1, 3, 40),
        (2, 0, 50),
        (2, 1, 60),
        (3, 7, 70),
        (3, 9, 80),
    ] {
        run(&mut db, &format!("INSERT INTO t VALUES ({a}, {b}, {v})"));
    }
    db
}

/// A table with CHECK constraints (constraints.md §4) — exercises the v4 catalog check
/// list: an auto-named single-column check, an explicitly-named multi-column check, and a
/// check whose persisted text exercises the token rendering (string literal with a doubled
/// quote, decimal literals, `>=`/`<=`), stored in name order
/// (price_range < t_b_check < t_note_check).
fn check_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (a int PRIMARY KEY, b int CHECK (b > 0), price numeric(8,2), \
         CONSTRAINT price_range CHECK (price >= 0.50 AND price <= 9999.99), note text, \
         CHECK (note = 'ok' OR note = 'a''b'))",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES (1, 5, 1.00, 'ok'), (2, NULL, 9999.99, 'a''b'), \
         (3, 100, 0.50, 'ok')",
    );
    db
}

/// A table with SECONDARY INDEXES (v5 — spec/design/indexes.md): the catalog reshape +
/// the index trees. The PK list order (b, a) differs from declaration order (the lifted
/// composite-PK narrowing); `i_u` covers a nullable uuid column holding a NULL (the
/// encoding.md §2.2 presence tag in stored index order — NULL last), and the unnamed
/// index auto-names to `t_a_b_idx`. Index records have empty payloads (key only).
fn index_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (a i32, b i32, u uuid, PRIMARY KEY (b, a))",
    );
    run(&mut db, "CREATE INDEX i_u ON t (u)");
    run(&mut db, "CREATE INDEX ON t (a, b)");
    run(
        &mut db,
        "INSERT INTO t VALUES (1, 10, '550e8400-e29b-41d4-a716-446655440000'),          (2, 10, NULL), (3, 20, '00000000-0000-0000-0000-000000000000')",
    );
    db
}

/// A table with UNIQUE indexes (v6 — the per-index flags byte, indexes.md §8): `t_v_key`
/// (a UNIQUE constraint's auto-name) over a nullable column holding two NULLs (NULLS
/// DISTINCT — both stored), the named two-column constraint `wv`, a CREATE UNIQUE INDEX
/// `uq`, and the plain index `nu` (flags 0 beside flags 1).
fn unique_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, v i32, w i32, UNIQUE (v), CONSTRAINT wv UNIQUE (w, v))",
    );
    run(&mut db, "CREATE INDEX nu ON t (v)");
    run(&mut db, "CREATE UNIQUE INDEX uq ON t (w)");
    run(
        &mut db,
        "INSERT INTO t VALUES (1, 10, 100), (2, NULL, 200), (3, NULL, 300)",
    );
    db
}

/// A table with an EXPRESSION index key (v26 — the per-index `0xFFFF` sentinel + canonical text,
/// indexes.md §6): a plain column index `t_email_idx` beside the UNIQUE expression index
/// `t_lower_idx` over `lower(email)`. The table is EMPTY (both index trees empty, root 0), so the
/// fixture isolates the v26 catalog change. Must match verify.rb's EXPR_INDEX_TABLE.
fn expr_index_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, email text)");
    run(&mut db, "CREATE INDEX ON t (email)");
    run(&mut db, "CREATE UNIQUE INDEX ON t (lower(email))");
    db
}

/// A table with PARTIAL index predicates (v27 — the `index_flags` bit1 + the canonical predicate
/// text after `index_root_page`, indexes.md §9): a plain partial index `t_amt_idx` and a UNIQUE
/// partial index `t_uact` (both `WHERE status = 'active'`) beside a non-partial `t_status_idx`
/// (bit1 clear, byte-identical to v26). The table is EMPTY (all three trees empty, root 0), so the
/// fixture isolates the v27 catalog change. Must match verify.rb's PARTIAL_INDEX_TABLE.
fn partial_index_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, status text, amt i32)",
    );
    run(&mut db, "CREATE INDEX ON t (amt) WHERE status = 'active'");
    run(
        &mut db,
        "CREATE UNIQUE INDEX t_uact ON t (amt) WHERE status = 'active'",
    );
    run(&mut db, "CREATE INDEX ON t (status)");
    db
}

/// The v46 ordered-index-keys fixture (spec/design/indexes.md §11, encoding.md §2.16): DESC / NULLS
/// FIRST / DESC NULLS LAST elements (index_flags bit4 + the option bytes, the ordered entry slots)
/// beside a plain index. Must match verify.rb's ORDERED_INDEX_TABLE.
fn ordered_index_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, v text, n i32, d decimal)",
    );
    run(&mut db, "CREATE INDEX t_v_desc ON t (v DESC)");
    run(&mut db, "CREATE INDEX t_n_nf ON t (n NULLS FIRST)");
    run(
        &mut db,
        "CREATE UNIQUE INDEX t_mix ON t (d DESC NULLS LAST, n)",
    );
    run(&mut db, "CREATE INDEX t_plain ON t (n)");
    run(
        &mut db,
        "INSERT INTO t VALUES (1, 'b', 10, 1.5), (2, NULL, NULL, NULL), (3, 'a', 20, -2), (4, 'ab', NULL, 100)",
    );
    db
}

fn timezone_index_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, ts timestamptz)",
    );
    run(
        &mut db,
        "CREATE INDEX t_zone_idx ON t ((ts AT TIME ZONE 'US/Eastern'),(ts AT TIME ZONE 'America/New_York')) WHERE ts IS NOT NULL",
    );
    db
}

/// The golden host function: `geo_hash(i64) -> i64 = a * 10`, IMMUTABLE, component
/// "com.example/geo_hash" at semantic version 1.
pub(crate) fn geo_hash_golden_function() -> jed::HostFunction {
    jed::HostFunction::new(
        "geo_hash",
        vec![ScalarType::Int64],
        ScalarType::Int64,
        |_ctx: &mut jed::HostContext<'_>, args: &[Value]| {
            let Value::Int(a) = &args[0] else {
                unreachable!("strict + resolved i64 arg")
            };
            Ok(Value::Int(a * 10))
        },
    )
    .volatility(jed::Volatility::Immutable)
    .component_id("com.example/geo_hash")
    .semantic_version(1)
}

/// A table with a HOST-FUNCTION index dependency (v31 — the `index_flags` bit2 + the persisted
/// dependency list after `index_root_page`, extensibility.md §8.1): the index `t_geo_idx` is on
/// `geo_hash(a)`, a host scalar function (i64 -> i64), component "com.example/geo_hash" at semantic
/// version 1. The table is EMPTY (the tree empty, root 0), so the fixture isolates the v31 catalog
/// change. Must match verify.rb's HOSTFUNC_INDEX_TABLE.
fn hostfunc_index_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i64 PRIMARY KEY, a i64)");
    run(&mut db, "CREATE INDEX t_geo_idx ON t (geo_hash(a))");
    db
}

/// A table with a HOST-FUNCTION check dependency (v35 — each check entry's `check_flags` byte + the
/// dependency list, extensibility.md §7.1.3): `t_a_check` calls no host function (flags 0) and
/// `t_a_check1` calls `geo_hash(a)` (flags 1 + the list). EMPTY table, so the fixture isolates the
/// v35 catalog change. Must match verify.rb's HOSTFUNC_CHECK_TABLE.
fn hostfunc_check_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i64 PRIMARY KEY, a i64 CHECK (a <> 0), CHECK (geo_hash(a) > 0))",
    );
    db
}

/// Host functions in a stored generated column and a domain check (v84, builtin-registration.md §7
/// step 7a): the stored generated column `g` calling `geo_hash` records its dependency after the
/// generation text (`generated_flags` 1 + the list), `h` without a host call writes the byte clear,
/// and the domain `small`'s check calling it records its list (`check_flags` bit1). Must match Go's
/// `hostfuncGeneratedTableDB`.
fn hostfunc_generated_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE DOMAIN small AS i64 CONSTRAINT small_check CHECK (geo_hash(VALUE) < 100)",
    );
    run(
        &mut db,
        "CREATE TABLE t (id i64 PRIMARY KEY, a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED, \
         h i64 GENERATED ALWAYS AS (a + 1) STORED, b small)",
    );
    run(&mut db, "INSERT INTO t (id, a, b) VALUES (1, 3, 4)");
    db
}

/// Generic host functions recorded by their slot spellings (v85, builtin-registration.md §7 step 7b):
/// code 27 for gen_hash's `family:integer` argument and `same_as_input` result, gen_first's
/// `anyarray` argument and `anyelement` result, and gen_mix's `family:integer` argument beside its
/// code-26 i64 argument and i64 result — each at component "com.example/gen", semantic version 1.
/// Index t_gen_idx keys gen_hash(a) and gen_first(xs) (its list sorted by name: gen_first, then
/// gen_hash), t_mix_idx gen_mix(a, id). EMPTY table, so the fixture isolates the v85 catalog change.
/// Must match Go's `hostfuncGenericIndexTableDB` and verify.rb's HOSTFUNC_GENERIC_INDEX_TABLE.
fn hostfunc_generic_index_table_db() -> Session {
    use super::host_generic_deps::{GEN_COMPONENT, gen_first, gen_hash, gen_mix};
    let environment = super::host_functions::registry(vec![
        gen_hash(GEN_COMPONENT, 1),
        gen_first(GEN_COMPONENT, 1),
        gen_mix(1),
    ]);
    let mut db = Database::create_memory(MemoryOptions {
        environment,
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i64 PRIMARY KEY, a i32, xs i64[])",
    );
    run(
        &mut db,
        "CREATE INDEX t_gen_idx ON t (gen_hash(a), gen_first(xs))",
    );
    run(&mut db, "CREATE INDEX t_mix_idx ON t (gen_mix(a, id))");
    db
}

/// Tables with FOREIGN KEY constraints (v11 — spec/design/constraints.md §6): pins the catalog
/// foreign-key list. Parent `p` (a PK + two UNIQUE constraints, the FK targets); child `c` with
/// four FKs covering every shape — a named FK to the UNIQUE column (`c_code_fk`), a self-reference
/// to the PK (`c_mgr_fkey`), an auto-named FK to the PK (`c_pid_fkey`), and an auto-named COMPOSITE
/// FK to the two-column UNIQUE (`c_x_y_fkey`, MATCH FULL). Their action bytes collectively pin
/// every v30 action code and the v40 match_full bit. Must match the Ruby reference's FK_TABLE (spec/fileformat/verify.rb).
fn fk_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE p (pid i32 PRIMARY KEY, code i32 UNIQUE, a i32, b i32, UNIQUE (a, b))",
    );
    run(
        &mut db,
        "INSERT INTO p VALUES (1, 100, 10, 20), (2, 200, 30, 40)",
    );
    run(
        &mut db,
        "CREATE TABLE c (id i32 PRIMARY KEY, pid i32, pcode i32, x i32, y i32, mgr i32, \
         FOREIGN KEY (pid) REFERENCES p (pid) ON DELETE RESTRICT, \
         CONSTRAINT c_code_fk FOREIGN KEY (pcode) REFERENCES p (code) ON DELETE SET NULL, \
         FOREIGN KEY (x, y) REFERENCES p (a, b) MATCH FULL ON DELETE CASCADE ON UPDATE SET DEFAULT, \
         FOREIGN KEY (mgr) REFERENCES c (id))",
    );
    run(
        &mut db,
        "INSERT INTO c VALUES (10, 1, 100, 10, 20, NULL), (11, 2, 200, 30, 40, 10)",
    );
    db
}

/// A table with ARRAY (`T[]`) columns (v10 — spec/design/array.md): pins the catalog array-column
/// entry (type_code 15 + the element-type descriptor, §3) and the compact value body (§4). An
/// `i32[]` (fixed-width elements: no per-element length prefix) and a `text[]`; row 2 has an EMPTY
/// array (ndim=0), row 3 a NULL element (the HAS_NULLS bitmap) and a whole-value NULL array (the
/// lone 0x01 tag). Must match the Ruby reference's ARRAY_TABLE (spec/fileformat/verify.rb).
fn array_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, xs i32[], tags text[])",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES (1, ARRAY[10, 20, 30], ARRAY['a', 'b'])",
    );
    run(&mut db, "INSERT INTO t VALUES (2, '{40,50}', '{}')");
    run(&mut db, "INSERT INTO t VALUES (3, ARRAY[1, NULL, 3], NULL)");
    // Row 4 pins the §12 shapes: a 2-D i32[] and a custom-lower-bound text[] (the lb i32 field).
    run(
        &mut db,
        "INSERT INTO t VALUES (4, ARRAY[ARRAY[10,20],ARRAY[30,40]], '[2:3]={x,y}')",
    );
    db
}

/// Expression DEFAULTs on array and range columns (v92, flags bit3): a string literal beside NOT NULL,
/// a constructor, and a range function; one row applies them, one overrides them. Must match
/// CONTAINER_DEFAULT_TABLE (spec/fileformat/verify.rb).
fn container_default_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, tags text[] NOT NULL DEFAULT '{}', \
         xs i32[] DEFAULT ARRAY[1, 2], r i32range DEFAULT int4range(1, 5))",
    );
    run(&mut db, "INSERT INTO t (id) VALUES (1)");
    run(&mut db, "INSERT INTO t VALUES (2, '{a}', NULL, 'empty')");
    db
}

/// Varbytes bodies whose length prefix takes one, two and three bytes (v94): array elements, a
/// composite field and constant defaults, each with a value past 65535 bytes. Must match
/// VARBYTES_LENGTH_TABLE (spec/fileformat/verify.rb).
fn varbytes_length_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    let long = |s: &str| s.repeat(70_000);
    run(&mut db, "CREATE TYPE c AS (n i32, s text)");
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, tags text[], c c)",
    );
    run(
        &mut db,
        &format!(
            "INSERT INTO t VALUES (1, ARRAY['', '{}', NULL, '{}', '{}'], ROW(1, '{}')), \
             (2, ARRAY['z'], ROW(2, 'short'))",
            "a".repeat(127),
            "b".repeat(128),
            long("x"),
            long("y")
        ),
    );
    run(
        &mut db,
        &format!(
            "CREATE TABLE u (id i32 PRIMARY KEY, bins bytea[], d text DEFAULT '{}', \
             j json DEFAULT '\"{}\"')",
            long("d"),
            long("j")
        ),
    );
    run(
        &mut db,
        &format!(
            "INSERT INTO u (id, bins) VALUES \
             (1, ARRAY['\\x00'::bytea, '\\x{}'::bytea, '\\x{}'::bytea])",
            "01".repeat(300),
            long("02")
        ),
    );
    db
}

/// A table with a GIN inverted index (v13 — the per-index index_kind byte, spec/design/gin.md):
/// `i_nums_gin` over an i32[] column (kind 1) beside an ordinary ordered index `i_n` over a
/// scalar column (kind 0 — a btree index cannot sit on the array column). Rows exercise term DEDUP
/// (row 2's duplicate 20), an EMPTY and a NULL whole-value array (rows 3/4 → no entries), and a
/// NULL element (row 5). Rows are inserted before the indexes so each builds via the sorted-bulk
/// path, matching the Ruby reference's GIN_ARRAY_TABLE.
/// `CREATE TABLE t (id i32 PRIMARY KEY, r i32range, br i64range)` with rows exercising every
/// range flags bit + the canonical-`[)` storage (spec/design/ranges.md §4): a finite `[)`, an
/// inclusive-upper literal that canonicalizes (`[1,5]` → `[1,6)`), the EMPTY range, infinite bounds
/// (lower-only, both), a NULL range, an exclusive-lower literal with infinite upper (`(5,)` →
/// `[6,)`), and a singleton (`[1,1]` → `[1,2)`). Pins range_table.jed cross-core.
fn range_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, r i32range, br i64range)",
    );
    run(&mut db, "INSERT INTO t VALUES (1, '[1,5)', '[10,20)')");
    run(&mut db, "INSERT INTO t VALUES (2, '[1,5]', NULL)");
    run(&mut db, "INSERT INTO t VALUES (3, 'empty', '(,100)')");
    run(&mut db, "INSERT INTO t VALUES (4, '(,)', '(5,)')");
    run(&mut db, "INSERT INTO t VALUES (5, NULL, '[1,1]')");
    db
}

/// A table with an i32range PRIMARY KEY — the first CONTAINER key (encoding.md §2.11). The
/// range-bounds key (empty/±∞/inclusivity framing around the i32 element key) lands in the key slot.
/// Rows are inserted in ASCENDING range_total_cmp order (empty, unbounded-lower, fully-unbounded,
/// then finite-bound) to match verify.rb's ascending-key tree builder.
fn range_pk_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (k i32range PRIMARY KEY, v i32)");
    run(&mut db, "INSERT INTO t VALUES ('empty', 0)");
    run(&mut db, "INSERT INTO t VALUES ('(,5)', 1)");
    run(&mut db, "INSERT INTO t VALUES ('(,)', 2)");
    run(&mut db, "INSERT INTO t VALUES ('[1,5)', 3)");
    run(&mut db, "INSERT INTO t VALUES ('[2,4)', 4)");
    run(&mut db, "INSERT INTO t VALUES ('[2,)', 5)");
    db
}

/// A table with an i32[] PRIMARY KEY — the SECOND container key (encoding.md §2.14), the first whose
/// key length varies with the element count. The array-elements-terminated key (per-element markers +
/// terminator + shape suffix) lands in the key slot. Rows are inserted in ASCENDING array_total_cmp
/// order (empty, shorter-prefix, element-wise, NULL element last) to match verify.rb's ascending-key
/// tree builder. Pins array_pk_table.jed cross-core.
fn array_pk_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE k (key i32[] PRIMARY KEY, v i32)");
    run(&mut db, "INSERT INTO k VALUES ('{}', 40)");
    run(&mut db, "INSERT INTO k VALUES ('{1,2}', 20)");
    run(&mut db, "INSERT INTO k VALUES ('{1,2,3}', 10)");
    run(&mut db, "INSERT INTO k VALUES ('{1,NULL}', 50)");
    run(&mut db, "INSERT INTO k VALUES ('{2}', 60)");
    db
}

/// A table with a `json` column (verbatim text body, type_code 18 — spec/design/json.md §4). The
/// stored bytes are the input text exactly (whitespace/key-order preserved), so this pins the
/// length-prefixed text-shaped json body. Pins json_table.jed cross-core.
fn json_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, j json)");
    run(&mut db, "INSERT INTO t VALUES (1, '{\"a\": 1}')");
    run(&mut db, "INSERT INTO t VALUES (2, '[1, 2, 3]')");
    run(&mut db, "INSERT INTO t VALUES (3, NULL)");
    db
}

/// A table with jsonpath values (format v75, spec/design/jsonpath.md §1): a jsonpath column, a
/// jsonpath[] column and a composite field of jsonpath, each stored as the path's canonical text
/// exactly as a json value is. The inputs are not canonical (`$.a` is stored as `$."a"`), so this
/// pins that the stored text is the compiler's rendering. Pins jsonpath_table.jed.
fn jsonpath_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TYPE pathrow AS (label text, path jsonpath)",
    );
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, p jsonpath, ps jsonpath[], r pathrow)",
    );
    run(
        &mut db,
        r#"INSERT INTO t VALUES (1, '$.a', '{"$.b","strict $.c[*]"}', ROW('x', '$ ? (@ > 1)'))"#,
    );
    run(&mut db, "INSERT INTO t VALUES (2, NULL, '{}', NULL)");
    run(
        &mut db,
        r#"INSERT INTO t VALUES (3, 'lax $.a.b[1 to last]', '{"$.x",NULL}', ROW('y', NULL))"#,
    );
    db
}

/// A table with a `jsonb` column (the canonical tagged-node tree, type_code 19 —
/// spec/design/json.md §2). The rows exercise every node tag: an object (NTAG_OBJECT) with a
/// number (NTAG_NUMBER), a nested array (NTAG_ARRAY) of a boolean (NTAG_TRUE) and JSON null
/// (NTAG_NULL); a bare string (NTAG_STRING); a bare number; and a SQL NULL. Pins jsonb_table.jed.
fn jsonb_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, j jsonb)");
    run(
        &mut db,
        "INSERT INTO t VALUES (1, '{\"a\": 1, \"b\": [true, null]}')",
    );
    run(&mut db, "INSERT INTO t VALUES (2, '\"hello\"')");
    run(&mut db, "INSERT INTO t VALUES (3, '42')");
    run(&mut db, "INSERT INTO t VALUES (4, NULL)");
    db
}

/// GIN v93. A common term spans multiple runs, and the other terms
/// force leaf splits with body-free routing keys on small pages.
fn gin_gap_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id bigint PRIMARY KEY, tags bigint[])",
    );
    run(
        &mut db,
        "INSERT INTO t SELECT g, ARRAY[0::bigint, g % 32] FROM generate_series(1,128) g",
    );
    run(&mut db, "CREATE INDEX i_tags_gin ON t USING gin (tags)");
    db
}

fn gin_array_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, nums i32[], n i32)",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES (1, '{10,20,30}', 1), (2, '{20,20,40}', 2), (3, '{}', 3), (4, NULL, 4), (5, '{10,NULL,50}', 5)",
    );
    run(&mut db, "CREATE INDEX i_n ON t (n)");
    run(&mut db, "CREATE INDEX i_nums_gin ON t USING gin (nums)");
    db
}

/// `i_tags_gin` over a `uuid[]` column (kind 1) — the non-integer GIN element-type golden
/// (spec/design/gin.md §3/§4): each GIN term is the element's 16-byte `uuid-raw16` key encoding,
/// so entries are `encode_uuid(term) ‖ storage_key` (empty payload), pinning that a uuid-element
/// GIN index serializes byte-identically across cores. Rows mirror `gin_array_table_db`: term DEDUP
/// (row 2's duplicate bb), an EMPTY and a NULL whole-value array (rows 3/4 → no entries), and a NULL
/// element (row 5). An ordinary ordered index `i_n` sits beside it (kind 0).
fn gin_uuid_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, tags uuid[], n i32)",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES \
         (1, '{00000000-0000-0000-0000-0000000000aa,00000000-0000-0000-0000-0000000000bb,00000000-0000-0000-0000-0000000000cc}', 1), \
         (2, '{00000000-0000-0000-0000-0000000000bb,00000000-0000-0000-0000-0000000000bb,00000000-0000-0000-0000-0000000000dd}', 2), \
         (3, '{}', 3), \
         (4, NULL, 4), \
         (5, '{00000000-0000-0000-0000-0000000000aa,NULL,00000000-0000-0000-0000-0000000000ee}', 5)",
    );
    run(&mut db, "CREATE INDEX i_n ON t (n)");
    run(&mut db, "CREATE INDEX i_tags_gin ON t USING gin (tags)");
    db
}

/// A GiST index over an `i32range` column (kind 2, v20 — spec/design/gist.md GX1): pins the
/// `index_kind = 2` byte and the persisted R-tree (page types 5/6). 6 bounded `[)` ranges + one
/// empty range and 90 more rows take several levels, exercising
/// both page types + post-order page allocation. Row 8's NULL range is not indexed. Mirrors the
/// Ruby reference's `GIST_RANGE_TABLE`.
fn gist_range_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, r i32range)");
    run(
        &mut db,
        "INSERT INTO t VALUES (1, '[1,5)'), (2, '[10,20)'), (3, '[3,8)'), (4, '[100,200)'), \
         (5, '[50,60)'), (6, '[15,25)'), (7, 'empty'), (8, NULL)",
    );
    run(
        &mut db,
        "INSERT INTO t SELECT g::i32, i32range(g::i32 * 10, g::i32 * 10 + 5) FROM generate_series(101, 190) g",
    );
    run(&mut db, "CREATE INDEX t_r_gist ON t USING gist (r)");
    db
}

/// A GiST index over a SCALAR `i32` column — the scalar `=` opclass (kind 2, v20 — spec/design/
/// gist.md GX2): pins the scalar bounding-key bytes (`[min,max]` over the order-preserving key
/// encoding, distinguished from a range bound by the indexed column's catalog type). 8 rows with
/// duplicate room numbers and 90 more rows take several levels, exercising both page types +
/// post-order allocation with the scalar bound codec. Row 9's NULL is not indexed. Mirrors the Ruby
/// reference's `GIST_SCALAR_TABLE`.
fn gist_scalar_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, room i32)");
    run(
        &mut db,
        "INSERT INTO t VALUES (1, 10), (2, 20), (3, 10), (4, 30), (5, 20), (6, 40), (7, 10), \
         (8, 50), (9, NULL)",
    );
    run(
        &mut db,
        "INSERT INTO t SELECT g::i32, (g % 5)::i32 * 10 FROM generate_series(101, 190) g",
    );
    run(&mut db, "CREATE INDEX t_room_gist ON t USING gist (room)");
    db
}

/// Two v90 expression keys with a plain key between them and a partial predicate.
fn gist_expression_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, lo i32, hi i32)",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES (1,9,1), (2,10,17), (3,3,5), (4,1,8), (5,6,8), (6,11,14)",
    );
    run(
        &mut db,
        "CREATE INDEX t_g ON t USING gist ((hi - lo), id, i32range(lo, hi)) WHERE id > 1",
    );
    db
}

/// An `EXCLUDE USING gist (room WITH =, during WITH &&)` constraint (GX3, v21 — spec/design/gist.md
/// §7/§8): pins the per-table exclusion catalog list (name + backing index name + the `(column,
/// operator)` element vector) AND the **multi-column** GiST node bytes (each leaf bound a scalar
/// `[min,max]` component concatenated with a range component). 7 rows and 90 more rows take several
/// levels. Row 8's NULL room is exempt (not indexed). Mirrors the Ruby reference's
/// `GIST_EXCLUDE_TABLE`.
fn gist_exclude_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE booking (id i32 PRIMARY KEY, room i32, during i32range, \
         EXCLUDE USING gist (room WITH =, during WITH &&))",
    );
    run(
        &mut db,
        "INSERT INTO booking VALUES (1, 101, '[10,20)'), (2, 101, '[20,30)'), \
         (3, 102, '[10,20)'), (4, 102, '[30,40)'), (5, 103, '[10,20)'), \
         (6, 104, '[50,60)'), (7, 105, '[1,5)'), (8, NULL, '[10,20)')",
    );
    run(
        &mut db,
        "INSERT INTO booking SELECT g::i32, 100 + (g * 7 % 4)::i32, i32range((g * 37 % 90)::i32 * 10 + 100, \
         (g * 37 % 90)::i32 * 10 + 105) FROM generate_series(101, 190) g",
    );
    db
}

/// The v45 exclusion follow-ons (spec/design/gist.md §7.1/§7.2): an `EXCLUDE USING btree` whose
/// backing index is an ordered, non-unique two-column B-tree, beside a partial `EXCLUDE USING gist …
/// WHERE (b > 0)` whose GiST index carries the predicate and holds only rows 1 and 4. Mirrors the Ruby
/// reference's `EXCLUDE_FOLLOWON_TABLE`.
fn exclude_followon_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, a i32, c text, span i32range, b i32, \
         EXCLUDE USING btree (a WITH =, c WITH =), \
         EXCLUDE USING gist (span WITH &&) WHERE (b > 0))",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES (1, 1, 'x', '[1,5)', 1), (2, 1, 'y', '[1,5)', 0), \
         (3, 2, 'x', '[3,8)', NULL), (4, NULL, 'x', '[10,20)', 2), (5, 1, NULL, '[2,4)', -1)",
    );
    db
}

/// The v65 GiST follow-ons (spec/design/gist.md §5.1): a standalone partial GiST index over a range
/// column beside a plain scalar GiST index. Mirrors the Ruby reference's `GIST_FOLLOWON_TABLE`.
fn gist_followon_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, room i32, span i32range, live boolean)",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES (1, 7, '[1,5)', true), (2, 7, '[3,8)', false), \
         (3, NULL, '[10,20)', true), (4, 9, NULL, true), (5, 9, '[2,4)', NULL)",
    );
    run(&mut db, "CREATE INDEX t_room_gist ON t USING gist (room)");
    run(
        &mut db,
        "CREATE INDEX t_span_live ON t USING gist (span) WHERE live",
    );
    db
}

/// `i_tags_gin` / `i_r_gin` — gIN indexes over f64[] and f32[] columns (kind 1) — the float GIN element golden
/// (spec/design/gin.md §2/§4): each GIN term is the element's canonicalizing float-order-preserving
/// key (encoding.md §2.8), so -0 and +0 share a term (row 1's tags) and every NaN is ONE term (row
/// 2), while the stored values keep -0's sign bit. Rows 3/4 hold an empty and a NULL whole-value
/// array (no entries) and row 5 NULL elements + a duplicate. An ordered index i_n sits beside them.
fn gin_float_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, tags f64[], r f32[], n i32)",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES \
         (1, '{1.5,-0,0}', '{-0,0.5}', 1), (2, '{NaN,Infinity,NaN}', '{NaN}', 2), \
         (3, '{}', NULL, 3), (4, NULL, '{}', 4), \
         (5, '{-Infinity,NULL,-2.5}', '{100.25,NULL,100.25}', 5)",
    );
    run(&mut db, "CREATE INDEX i_n ON t (n)");
    run(&mut db, "CREATE INDEX i_tags_gin ON t USING gin (tags)");
    run(&mut db, "CREATE INDEX i_r_gin ON t USING gin (r)");
    db
}

/// `i_v_gin` — a GIN index over an interval[] column (kind 1) — the interval GIN element golden
/// (spec/design/gin.md §2/§4): each GIN term is the element's 16-byte `interval-span-i128` key
/// (encoding.md §2.10), so row 1's span-equal `1 mon` / `30 days` / `720:00:00` are ONE term and
/// row 2's duplicate `-1 day` one more, while the stored values keep their own fields. Rows 3/4
/// hold an empty and a NULL whole-value array (no entries) and row 5 a NULL element. An ordered
/// index i_n sits beside it.
fn gin_interval_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, v interval[], n i32)",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES \
         (1, '{1 mon,30 days,720:00:00}', 1), (2, '{-1 day,1 sec,-1 day}', 2), (3, '{}', 3), \
         (4, NULL, 4), (5, '{100 years,NULL,-1 mon}', 5)",
    );
    run(&mut db, "CREATE INDEX i_n ON t (n)");
    run(&mut db, "CREATE INDEX i_v_gin ON t USING gin (v)");
    db
}

/// A GIN index over a text[] column (the text GIN element golden, spec/design/gin.md §4.2): each term
/// is the element's C text key; a duplicate, the empty string, a two-byte character, NULL elements,
/// and empty / NULL arrays. An ordered index i_n sits beside it.
fn gin_text_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, tags text[], n i32)",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES (1, '{red,blue,red}', 1), (2, '{\"\",é,NULL}', 2), (3, '{}', 3), \
         (4, NULL, 4), (5, '{\"a b\",red}', 5)",
    );
    run(&mut db, "CREATE INDEX i_n ON t (n)");
    run(&mut db, "CREATE INDEX i_tags_gin ON t USING gin (tags)");
    db
}

/// GIN indexes over a decimal[] and a bytea[] column (the decimal / bytea GIN element golden,
/// spec/design/gin.md §4.3): 1.5 and 1.50 are one decimal term, a duplicate bytea one entry, an
/// embedded 0x00 and the empty bytea are terms, NULL elements and empty / NULL arrays have none. An
/// ordered index i_n sits beside them. Must match verify.rb's GIN_DECIMAL_BYTEA_TABLE.
fn gin_decimal_bytea_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, d decimal[], b bytea[], n i32)",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES (1, '{1.5,2,1.50}', ARRAY['\\x61'::bytea, '\\x61'::bytea], 1), \
         (2, '{-7,0.00,NULL}', ARRAY['\\x00ff'::bytea, '\\x'::bytea, NULL], 2), \
         (3, '{}', '{}', 3), (4, NULL, NULL, 4), (5, '{100,1.5}', ARRAY['\\x0000'::bytea], 5)",
    );
    run(&mut db, "CREATE INDEX i_n ON t (n)");
    run(&mut db, "CREATE INDEX i_d_gin ON t USING gin (d)");
    run(&mut db, "CREATE INDEX i_b_gin ON t USING gin (b)");
    db
}

/// A multi-column GIN index over an i32[] and a jsonb column (the v47 golden, spec/design/gin.md
/// §4.4): every entry is column_tag ‖ term ‖ storage key; NULL and empty values contribute nothing.
fn gin_multi_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, nums i32[], doc jsonb)",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES (1, '{1,2}', '{\"a\": 1}'), (2, '{2,2}', NULL), (3, NULL, '[\"x\"]'), (4, '{}', '{}')",
    );
    run(
        &mut db,
        "CREATE INDEX i_multi_gin ON t USING gin (nums, doc)",
    );
    db
}

/// A GIN index over a jsonb column (the jsonb_ops golden, spec/design/gin.md §2.1/§4.1): keys at two
/// levels, an array string element (KEY term) beside a member string value (STRING term), a boolean
/// and a JSON null; a top-level array whose 1.5 and 1.50 are ONE number term; a top-level string; `{}`
/// and a SQL NULL (no entries); a negative number. An ordered index i_n sits beside it.
fn gin_jsonb_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, doc jsonb, n i32)",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES \
         (1, '{\"a\": 1, \"b\": [true, null, \"x\"], \"c\": {\"d\": \"e\"}}', 1), \
         (2, '[\"x\", 1.5, 1.50, false, {\"a\": 2}]', 2), (3, '\"x\"', 3), (4, '{}', 4), \
         (5, NULL, 5), (6, '-0.001', 6)",
    );
    run(&mut db, "CREATE INDEX i_n ON t (n)");
    run(&mut db, "CREATE INDEX i_doc_gin ON t USING gin (doc)");
    db
}

/// A table with no primary key — exercises the stored synthetic i64 rowid key.
fn nopk_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE r (a i16, b i64)");
    for (a, b) in [(7, 70), (8, 80), (9, 90)] {
        run(&mut db, &format!("INSERT INTO r VALUES ({a}, {b})"));
    }
    db
}

/// 18 rows whose wide text padding forces a HEIGHT-2 tree (an interior node whose children are
/// themselves interior nodes) at page_size 256 — exercises interior-of-interior child pointers and
/// post-order page allocation across a deeper tree (spec/fileformat/format.md).
/// Degenerate interior fan-out (format.md "Interior node" / "Fan-out"; bplus-reshape.md §4.2):
/// a secondary index over near-`RECORD_MAX(0)` text keys — each 112-byte entry key packs two per
/// index leaf, and two separators overflow an interior page, so the second leaf split takes the
/// pinned `N = 2 → m = 1` interior split and leaves a legal N = 0 interior on disk. The table
/// rows externalize their (incompressible filler64) text. Must match verify.rb's MAX_SEP_TABLE.
fn max_sep_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE m (id i32 PRIMARY KEY, s text)");
    run(&mut db, "CREATE INDEX i_s ON m (s)");
    let tail = filler_text(104);
    for i in 0..6u8 {
        let s = format!("{}{}", (b'A' + i) as char, tail);
        run(&mut db, &format!("INSERT INTO m VALUES ({}, '{s}')", i + 1));
    }
    db
}

fn tall_tree_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, pad text)");
    for i in 1..=18i64 {
        let pad = format!("row-{i:02}-{}", "x".repeat(48));
        run(&mut db, &format!("INSERT INTO t VALUES ({i}, '{pad}')"));
    }
    db
}

/// A table with a text column — exercises the value codec's text branch (u16 length +
/// UTF-8 bytes): the empty string, an embedded quote, a 2-byte char (é), a NULL text
/// value, and a 4-byte astral char (😀). The PK stays i32 (no text key this slice).
fn text_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, s text)");
    run(&mut db, "INSERT INTO t VALUES (1, 'alice')");
    run(&mut db, "INSERT INTO t VALUES (2, '')");
    run(&mut db, "INSERT INTO t VALUES (3, 'O''Brien')");
    run(&mut db, "INSERT INTO t VALUES (4, 'café')");
    run(&mut db, "INSERT INTO t VALUES (5, NULL)");
    run(&mut db, "INSERT INTO t VALUES (6, '😀')");
    db
}

/// A table with a bounded `varchar(5)` column beside an unbounded `text` column — the v22
/// text-column `u32 varchar_max_len` typmod slot (spec/design/types.md §15). Stored values are
/// within the limit. Must match `spec/fileformat/verify.rb`'s `VARCHAR_TABLE`.
fn varchar_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, code varchar(5), note text)",
    );
    run(&mut db, "INSERT INTO t VALUES (1, 'alice', 'hi')");
    run(&mut db, "INSERT INTO t VALUES (2, 'ab', NULL)");
    run(&mut db, "INSERT INTO t VALUES (3, '', 'long note text')");
    db
}

/// A table with a boolean column — exercises the value codec's boolean branch (a single
/// bool-byte, 0x00 false / 0x01 true) plus a NULL boolean. The PK stays i32 (the boolean
/// PRIMARY KEY case is `bool_pk_table_db`).
fn bool_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, flag boolean)");
    run(&mut db, "INSERT INTO t VALUES (1, TRUE)");
    run(&mut db, "INSERT INTO t VALUES (2, FALSE)");
    run(&mut db, "INSERT INTO t VALUES (3, NULL)");
    db
}

/// A table with a boolean PRIMARY KEY (the second golden with a NON-integer stored key, after
/// uuid) — the `bool-byte` key encoding (bare 1 byte 0x00 false / 0x01 true, no presence tag
/// since a PK is NOT NULL, spec/design/encoding.md §2.9), plus a nullable boolean value column.
/// Rows go in via INSERT and the store sorts them into key (byte) order: false (0x00) then true
/// (0x01). Must match spec/fileformat/verify.rb's BOOL_PK_TABLE.
fn bool_pk_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (k boolean PRIMARY KEY, v boolean)");
    run(&mut db, "INSERT INTO t VALUES (FALSE, TRUE)");
    run(&mut db, "INSERT INTO t VALUES (TRUE, NULL)");
    db
}

/// A table with a text PRIMARY KEY (the first golden with a VARIABLE-WIDTH non-integer stored
/// key) — the `text-terminated-escape` key encoding (encoding.md §2.4). Rows go in via INSERT and
/// the store sorts them into key (code-point / byte) order: "" < "Zeta"(0x5A) < "apple"(0x61) <
/// "banana"(0x62) < "é"(0xC3). Must match spec/fileformat/verify.rb's TEXT_PK_TABLE.
fn text_pk_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (k text PRIMARY KEY, v i32)");
    run(&mut db, "INSERT INTO t VALUES ('', 4)");
    run(&mut db, "INSERT INTO t VALUES ('Zeta', NULL)");
    run(&mut db, "INSERT INTO t VALUES ('apple', 2)");
    run(&mut db, "INSERT INTO t VALUES ('banana', 3)");
    run(&mut db, "INSERT INTO t VALUES ('é', 5)");
    db
}

/// A table with a bytea PRIMARY KEY (the `bytea-terminated-escape` key encoding, encoding.md §2.6)
/// — like text but over raw bytes, so the embedded-0x00 escape is exercised. The store sorts into
/// unsigned-byte (key) order: '' < \x00 < \x61 < \x6100ff62 < \x6161 < \x62. Must match
/// spec/fileformat/verify.rb's BYTEA_PK_TABLE.
fn bytea_pk_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (k bytea PRIMARY KEY, v i32)");
    run(&mut db, r"INSERT INTO t VALUES ('\x', 5)");
    run(&mut db, r"INSERT INTO t VALUES ('\x00', 6)");
    run(&mut db, r"INSERT INTO t VALUES ('\x61', 1)");
    run(&mut db, r"INSERT INTO t VALUES ('\x6100ff62', 4)");
    run(&mut db, r"INSERT INTO t VALUES ('\x6161', 2)");
    run(&mut db, r"INSERT INTO t VALUES ('\x62', 3)");
    db
}

/// A table with an (unconstrained) decimal PRIMARY KEY (the `decimal-order-preserving` key
/// encoding, encoding.md §2.5) — the first variable-width SIGNED key. The store sorts into numeric
/// (= key) order: -2.5 < -0.5 < 0 < 0.25 < 1.5 < 10 < 100.50; "100.50" stores scale 2 in its value
/// body but normalizes in the key. Must match spec/fileformat/verify.rb's DECIMAL_PK_TABLE.
fn decimal_pk_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (k decimal PRIMARY KEY, v i32)");
    run(&mut db, "INSERT INTO t VALUES (-2.5, 6)");
    run(&mut db, "INSERT INTO t VALUES (-0.5, 5)");
    run(&mut db, "INSERT INTO t VALUES (0, 4)");
    run(&mut db, "INSERT INTO t VALUES (0.25, 1)");
    run(&mut db, "INSERT INTO t VALUES (1.5, 2)");
    run(&mut db, "INSERT INTO t VALUES (10, 3)");
    run(&mut db, "INSERT INTO t VALUES (100.50, 7)");
    db
}

/// A table with an (unconstrained) interval PRIMARY KEY (the interval-span-i128 encoding,
/// encoding.md §2.10) — the first fixed-width SIGNED 16-byte key. Stored in canonical-span
/// (= key) order: -1 mon < -1 day < 0 < 1 sec < 1 day < 1 mon < 100 years. All spans distinct
/// (span-equal intervals would collide on the span key). Inserted in ascending key order — the
/// builder splits a node by inserting ascending (verify.rb `build_tree`), so the core must match
/// that order for byte-identical pages; the out-of-order-insert proof lives in the conformance test.
fn interval_pk_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (k interval PRIMARY KEY, v i32)");
    run(&mut db, "INSERT INTO t VALUES ('-1 mon', 6)");
    run(&mut db, "INSERT INTO t VALUES ('-1 day', 5)");
    run(&mut db, "INSERT INTO t VALUES ('0 seconds', 4)");
    run(&mut db, "INSERT INTO t VALUES ('1 sec', 1)");
    run(&mut db, "INSERT INTO t VALUES ('1 day', 2)");
    run(&mut db, "INSERT INTO t VALUES ('1 mon', 3)");
    run(&mut db, "INSERT INTO t VALUES ('100 years', 7)");
    db
}

/// A table with a decimal column — exercises the value codec's decimal branch (flags + u16
/// scale + u16 ndigits + base-10⁴ groups) and the catalog typmod: an unconstrained `numeric`
/// column `d` and a constrained `numeric(10,2)` column `m` (values already at scale 2, so a
/// no-op coercion). Covers positive, negative, zero, a multi-group coefficient, and a NULL.
fn decimal_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, d numeric, m numeric(10,2))",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES (1, 1.50, 1.50), (2, -12345.6789, -12.34), \
         (3, 0.00, 0.00), (4, 100000000.000001, 100.00), (5, NULL, NULL)",
    );
    db
}

/// Every v52 leaf form (format.md "Leaf node"). Table `t`: a fixed-key tree whose two leading
/// primary-key columns are elided, a long shared key prefix, a dictionary column (`status`),
/// base-plus-offsets over a fixed-width numeric slot and a timestamp, packed integer arrays (with
/// NULLs and empty arrays), a mostly-NULL text column, and an index over `status`. Table `u`:
/// variable-length text keys with a shared prefix and a key directory, a column of one value
/// (offset width 0), and all-NULL columns. Rows are inserted in key order, one statement each.
/// multiway_split_db is a tree shaped by single-row edits that take the multi-way leaf split
/// (format.md "Multi-way split"), at page size 512. Table a: dense leaves whose v and x columns
/// store no offsets, each edited leaf holding 16 distant v values before the edited row and 16
/// distant x values after it (each stored whole, region kind 6, which keeps up to 16); one replaced
/// row and one inserted row take distant values in both columns, so a half holding either of them
/// and either group holds 17, which no region stores whole, no two-way split fits, and each leaf
/// splits in three. Table b: keys outside a shared prefix land at a leaf's edge and split two-way.
fn multiway_split_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: golden_page_size_of("multiway_split.jed"),
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE a (id i32 PRIMARY KEY, v i64, x i64)");
    const FAR: i64 = 4_000_000_000_000;
    for i in 1..=600 {
        let (v, x) = match i {
            2..=17 => (FAR, 7),
            90..=105 => (7, FAR),
            115..=130 => (-FAR, 7),
            175..=190 => (7, -FAR),
            _ => (7, 7),
        };
        if i != 160 {
            run(&mut db, &format!("INSERT INTO a VALUES ({i}, {v}, {x})"));
        }
    }
    run(
        &mut db,
        "UPDATE a SET v = 8000000000000, x = 8000000000000 WHERE id = 60",
    );
    run(
        &mut db,
        "INSERT INTO a VALUES (160, -8000000000000, -8000000000000)",
    );
    run(&mut db, "CREATE TABLE b (k text PRIMARY KEY, n i32)");
    for i in 0..306 {
        run(
            &mut db,
            &format!("INSERT INTO b VALUES ('customer/acct/{i:03}', 1)"),
        );
    }
    run(&mut db, "INSERT INTO b VALUES ('a', 2)");
    run(&mut db, "INSERT INTO b VALUES ('z', 3)");
    run(&mut db, "INSERT INTO b VALUES ('customer/b', 5)");
    run(&mut db, "INSERT INTO b VALUES ('customer/a', 4)");
    db
}

fn compact_leaf_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (tenant i32, id i64, status text, amount numeric(10,2), ts timestamp, \
         tags i32[], note text, PRIMARY KEY (tenant, id))",
    );
    run(&mut db, "CREATE INDEX t_status_idx ON t (status)");
    let statuses = ["open", "closed", "void"];
    for i in 0..60 {
        let tags = match i % 10 {
            0 => "NULL".to_string(),
            1 => "'{}'".to_string(),
            _ => format!("ARRAY[{}, {}]", i % 5, i % 7),
        };
        let note = if i % 20 == 3 { "'n'" } else { "NULL" };
        run(
            &mut db,
            &format!(
                "INSERT INTO t VALUES (7, {}, '{}', {}.{:02}, '2024-01-01 {:02}:{:02}:00', {}, {})",
                1000 + i,
                statuses[i % 3],
                100 + i,
                i,
                i / 60,
                i % 60,
                tags,
                note
            ),
        );
    }
    run(
        &mut db,
        "CREATE TABLE u (name text PRIMARY KEY, n i16, flag boolean, z i32)",
    );
    for i in 0..30 {
        run(
            &mut db,
            &format!("INSERT INTO u VALUES ('user/alpha/{i:02}', 5, NULL, NULL)"),
        );
    }
    db
}

/// Fixed-width stored `numeric(p,s)` (format.md v51): a 2-byte `numeric(4,2)`, a 4-byte
/// `numeric(9,0)`, and an 8-byte `numeric(18,6)` slot column beside a `numeric(19,2)` column, which
/// keeps the variable-width codec. Each column's extremes, zero, a NULL, and a second leaf.
fn decimal_fixed_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, a numeric(4,2), b numeric(9,0), c numeric(18,6), \
         w numeric(19,2))",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES \
         (1, 99.99, 999999999, 999999999999.999999, 99999999999999999.99), \
         (2, -99.99, -999999999, -999999999999.999999, -99999999999999999.99), \
         (3, 0.00, 0, 0.000000, 0.00), (4, 0.01, 1, 0.000001, 0.01), \
         (5, NULL, NULL, NULL, NULL), (6, -0.50, -42, -1.500000, NULL)",
    );
    for i in 7..=18 {
        run(
            &mut db,
            &format!(
                "INSERT INTO t VALUES ({i}, {i}.25, {}, {}.000{i:03}, {i}.00)",
                i * 1000,
                i * 7
            ),
        );
    }
    db
}

/// A table with a bytea column — exercises the value codec's bytea branch (u16 length + raw
/// bytes): a multi-byte value (a-f hex), the empty byte string, embedded 0x00 bytes, a high
/// byte (0xFF), a NULL, and a lone 0x00. The PK stays i32 (no bytea key this slice).
/// Literals are the `\x` hex input form, adapting to the bytea column (types.md §6).
fn bytea_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, b bytea)");
    run(&mut db, "INSERT INTO t VALUES (1, '\\xdeadbeef')");
    run(&mut db, "INSERT INTO t VALUES (2, '\\x')");
    run(&mut db, "INSERT INTO t VALUES (3, '\\x000102')");
    run(&mut db, "INSERT INTO t VALUES (4, '\\xff')");
    run(&mut db, "INSERT INTO t VALUES (5, NULL)");
    run(&mut db, "INSERT INTO t VALUES (6, '\\x00')");
    db
}

/// Incompressible filler (spec/fileformat/format.md "Fixtures"): xorshift32(seed "JEDB") mapped
/// to a 64-char alphabet (text) or raw bytes (bytea). High-entropy, so the LZ4 encoder never wins
/// store-smaller and the value deterministically stays PLAIN. Mirrors verify.rb's filler_text /
/// filler_bytes; each call restarts at the seed.
const ALPHA64: &[u8] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";
const FILLER_SEED: u32 = 0x4A45_4442;

fn filler_step(mut x: u32) -> u32 {
    x ^= x << 13;
    x ^= x >> 17;
    x ^ (x << 5)
}

fn filler_text(n: usize) -> String {
    let mut x = FILLER_SEED;
    let mut out = String::with_capacity(n);
    for _ in 0..n {
        x = filler_step(x);
        out.push(ALPHA64[(x % 64) as usize] as char);
    }
    out
}

fn filler_bytes_hex(n: usize) -> String {
    let mut x = FILLER_SEED;
    let mut out = String::with_capacity(n * 2);
    for _ in 0..n {
        x = filler_step(x);
        out.push_str(&format!("{:02x}", x % 256));
    }
    out
}

/// A table with large INCOMPRESSIBLE text + bytea values that spill OUT-OF-LINE PLAIN to overflow
/// pages (spec/design/large-values.md §12): at page_size 256 a ~600/300-byte value exceeds
/// RECORD_MAX (114); compression is attempted first (Slice B) but rejected by store-smaller, so
/// the record holds a 0x02 pointer and the raw bytes live in a page_type-4 chain. Row 1 spills
/// both columns (multi-page chains), row 2 stays inline, row 3 is NULL/NULL. Must match the Ruby
/// reference's OVERFLOW_TABLE (spec/fileformat/verify.rb).
fn overflow_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, body text, blob bytea)",
    );
    run(
        &mut db,
        &format!(
            "INSERT INTO t VALUES (1, '{}', '\\x{}')",
            filler_text(600),
            filler_bytes_hex(300)
        ),
    );
    run(&mut db, "INSERT INTO t VALUES (2, 'small', '\\xcafe')");
    run(&mut db, "INSERT INTO t VALUES (3, NULL, NULL)");
    db
}

/// A table with large COMPRESSIBLE values exercising Slice B's forms (large-values.md §13,
/// format.md "Large values", lz4.md): row 1's "x"-run text and 0xAB-run bytea both become 0x03
/// inline-compressed; row 2's half-filler/half-run text compresses to ~200 B — smaller than plain
/// but still over RECORD_MAX → 0x04 external-compressed (a chain carrying the COMPRESSED block);
/// row 3 stays inline-plain; row 4 is NULL/NULL. Must match the Ruby reference's COMPRESSED_TABLE.
fn compressed_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, body text, blob bytea)",
    );
    run(
        &mut db,
        &format!(
            "INSERT INTO t VALUES (1, '{}', '\\x{}')",
            "x".repeat(600),
            "ab".repeat(200)
        ),
    );
    run(
        &mut db,
        &format!(
            "INSERT INTO t VALUES (2, '{}{}', NULL)",
            filler_text(200),
            "y".repeat(200)
        ),
    );
    run(&mut db, "INSERT INTO t VALUES (3, 'tiny', '\\xcafe')");
    run(&mut db, "INSERT INTO t VALUES (4, NULL, NULL)");
    db
}

/// A table with a uuid PRIMARY KEY (the first golden with a NON-integer stored key — the
/// load-bearing §8 cross-core key-path proof) plus a nullable uuid column. Exercises the value
/// codec's fixed-16-byte uuid branch (no length prefix), the uuid key encoding (bare 16 bytes),
/// a present and a NULL uuid value, and the nil/max boundary UUIDs. Rows go in via INSERT and
/// the store sorts them into key (byte) order. Must match spec/fileformat/verify.rb's UUID_TABLE.
fn uuid_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id uuid PRIMARY KEY, ref uuid)");
    run(
        &mut db,
        "INSERT INTO t VALUES \
         ('00000000-0000-0000-0000-000000000000', '550e8400-e29b-41d4-a716-446655440000'), \
         ('550e8400-e29b-41d4-a716-446655440000', NULL), \
         ('f47ac10b-58cc-4372-a567-0e02b2c3d479', '00000000-0000-0000-0000-000000000000'), \
         ('ffffffff-ffff-ffff-ffff-ffffffffffff', 'ffffffff-ffff-ffff-ffff-ffffffffffff')",
    );
    db
}

/// A table exercising the DEFAULT column constraint on disk — the catalog flags bit2 + the
/// pre-evaluated default value (written after the typmod). Covers an int default, a text
/// default, a DEFAULT NULL, a NOT NULL column with a default, a decimal default coerced to
/// numeric(6,2), and a plain no-default column. Row 1 takes every default; row 2 provides all.
fn default_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, n i32 DEFAULT 0, note text DEFAULT 'none', \
         maybe i32 DEFAULT NULL, req i32 NOT NULL DEFAULT 7, amt numeric(6,2) DEFAULT 1.5, \
         plain i16)",
    );
    run(&mut db, "INSERT INTO t (id) VALUES (1)");
    run(
        &mut db,
        "INSERT INTO t VALUES (2, 42, 'hi', 5, 9, 2.00, 100)",
    );
    db
}

/// A table with EXPRESSION column defaults (v8) — the catalog flags bit3 (default_is_expr) + the
/// expr-text written after the typmod: a `uuid DEFAULT uuidv7()`, an `i32 DEFAULT 1 + 1`, a
/// CONSTANT default beside them (bit2), and a plain no-default column. EMPTY table — the catalog
/// encoding is the cross-core proof; the per-row evaluation is covered by the conformance corpus.
fn default_expr_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, g uuid DEFAULT uuidv7(), n i32 DEFAULT 1 + 1, \
         k i32 DEFAULT 7, plain i16)",
    );
    db
}

/// Stored generated columns (format v55, spec/design/generated-columns.md §6): column flags bit7
/// `is_generated` with bit3, the generation text in the expr-text slot — scalar, NOT NULL text,
/// array and range entries. EMPTY table — the catalog encoding is the cross-core proof.
fn generated_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, a i32, \
         g i32 GENERATED ALWAYS AS (a * 2) STORED, \
         s text NOT NULL GENERATED ALWAYS AS (a::text || 'x') STORED, \
         arr i32[] GENERATED ALWAYS AS (ARRAY[a, id]) STORED, \
         r i32range GENERATED ALWAYS AS (i32range(a, a + 1)) STORED)",
    );
    db
}

/// Virtual generated columns (format v62, spec/design/generated-columns.md §9): column flags bit0
/// `generated_virtual` with bit7 and bit3 on scalar, NOT NULL decimal(6,1), array and range entries,
/// beside a stored one. Every row stores NULL in every virtual slot.
fn generated_virtual_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, a i32, \
         v i32 GENERATED ALWAYS AS (a * 2), \
         d decimal(6,1) NOT NULL GENERATED ALWAYS AS (coalesce(a, 0) / 3.0) VIRTUAL, \
         arr i32[] GENERATED ALWAYS AS (ARRAY[a, id]) VIRTUAL, \
         r i32range GENERATED ALWAYS AS (i32range(a, a + 1)), \
         s i32 GENERATED ALWAYS AS (a + 1) STORED)",
    );
    run(&mut db, "INSERT INTO t (id, a) VALUES (1, 10), (2, NULL)");
    db
}

/// A table with a timestamp column — exercises the value codec's i64-instant branch (type
/// code 8): a positive instant, a pre-1970 negative one, a BC-era one, the ±infinity sentinels,
/// and a NULL. The literals parse to the same micros the golden stores. The PK stays i32 (a
/// timestamp PK is supported, but the value-codec branch is the point here).
fn timestamp_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, ts timestamp)");
    run(&mut db, "INSERT INTO t VALUES (1, '2024-01-01 12:00:00')");
    run(&mut db, "INSERT INTO t VALUES (2, '1969-12-31 23:59:59.5')");
    run(
        &mut db,
        "INSERT INTO t VALUES (3, '0001-01-01 00:00:00 BC')",
    );
    run(&mut db, "INSERT INTO t VALUES (4, '-infinity')");
    run(&mut db, "INSERT INTO t VALUES (5, 'infinity')");
    run(&mut db, "INSERT INTO t VALUES (6, NULL)");
    db
}

/// A table with a timestamptz column (type code 9) — the same 8-byte branch; the `+05` literal
/// normalizes to UTC before storage.
fn timestamptz_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, ts timestamptz)",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES (1, '2024-01-01 12:00:00+00')",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES (2, '2024-01-01 12:00:00+05')",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES (3, '1969-12-31 23:59:59.5+00')",
    );
    run(&mut db, "INSERT INTO t VALUES (4, '-infinity')");
    run(&mut db, "INSERT INTO t VALUES (5, 'infinity')");
    run(&mut db, "INSERT INTO t VALUES (6, NULL)");
    db
}

/// A table with an interval column (type code 11) — the fixed 16-byte value-codec branch
/// (i32 months ‖ i32 days ‖ i64 micros). A positive multi-field value, a negative value, the
/// zero interval, a months-only `'1 mon'` vs a span-equal-but-byte-distinct `'30 days'`, and a
/// NULL. The bare-string literals adapt to the interval column. PK stays i32.
fn interval_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, d interval)");
    run(&mut db, "INSERT INTO t VALUES (1, '1 mon 2 days 03:04:05')");
    run(&mut db, "INSERT INTO t VALUES (2, '-1 day')");
    run(&mut db, "INSERT INTO t VALUES (3, '0 seconds')");
    run(&mut db, "INSERT INTO t VALUES (4, '1 mon')");
    run(&mut db, "INSERT INTO t VALUES (5, '30 days')");
    run(&mut db, "INSERT INTO t VALUES (6, NULL)");
    db
}

/// A table with a f64 column (type code 12) — the 8-byte IEEE value-codec branch. A positive
/// fraction, a negative value, +0 and -0 (the sign bit is preserved on disk — distinct bytes), both
/// infinities, a canonicalized NaN (stored as the single quiet pattern `0x7FF8…000`), a NULL, and
/// `f64::MAX` (a full mantissa). Finite values enter via bare numeric literals (decimal adaptation);
/// the specials enter via typed literals in `INSERT ... SELECT` (a VALUES slot takes only bare
/// literals this slice — float.md). PK stays i32 here so this exercises the float VALUE codec in a
/// nullable non-key column (the float PRIMARY KEY form is `float64_pk_table_db`).
fn float64_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, d f64)");
    run(&mut db, "INSERT INTO t VALUES (1, 1.5)");
    run(&mut db, "INSERT INTO t VALUES (2, -2.5)");
    run(&mut db, "INSERT INTO t VALUES (3, 0.0)");
    run(&mut db, "INSERT INTO t SELECT 4, f64 '-0'");
    run(&mut db, "INSERT INTO t SELECT 5, f64 'Infinity'");
    run(&mut db, "INSERT INTO t SELECT 6, f64 '-Infinity'");
    run(&mut db, "INSERT INTO t SELECT 7, f64 'NaN'");
    run(&mut db, "INSERT INTO t VALUES (8, NULL)");
    run(
        &mut db,
        "INSERT INTO t SELECT 9, f64 '1.7976931348623157e308'",
    );
    db
}

/// A table with a f32 column (type code 13) — the 4-byte IEEE branch. The same special-value
/// coverage as `float64_table_db` (canonicalized NaN → `0x7FC00000`) plus 100.25 (exactly
/// representable in binary32). PK stays i32.
fn float32_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, r f32)");
    run(&mut db, "INSERT INTO t VALUES (1, 1.5)");
    run(&mut db, "INSERT INTO t VALUES (2, -2.5)");
    run(&mut db, "INSERT INTO t VALUES (3, 0.0)");
    run(&mut db, "INSERT INTO t SELECT 4, f32 '-0'");
    run(&mut db, "INSERT INTO t SELECT 5, f32 'Infinity'");
    run(&mut db, "INSERT INTO t SELECT 6, f32 '-Infinity'");
    run(&mut db, "INSERT INTO t SELECT 7, f32 'NaN'");
    run(&mut db, "INSERT INTO t VALUES (8, NULL)");
    run(&mut db, "INSERT INTO t VALUES (9, 100.25)");
    db
}

/// A table with a `f64` PRIMARY KEY (the `float-order-preserving` key, encoding.md §2.8): the B-tree
/// iterates float keys in the float total order (`-Inf < finite < +Inf < NaN`; `-0 = +0`). In-contract
/// literal values only (no transcendentals), so the image is cross-core byte-identical. Specials enter
/// via `INSERT … SELECT` typed literals (a VALUES slot takes only bare literals this slice). The row
/// set matches `FLOAT64_PK_TABLE` in spec/fileformat/verify.rb; insertion order is irrelevant (the PK
/// store sorts by encoded key).
fn float64_pk_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE fk (k f64 PRIMARY KEY, v i32)");
    run(&mut db, "INSERT INTO fk VALUES (1.5, 1)");
    run(&mut db, "INSERT INTO fk SELECT f64 '-Infinity', 2");
    run(&mut db, "INSERT INTO fk VALUES (0.0, 3)");
    run(&mut db, "INSERT INTO fk SELECT f64 'NaN', 4");
    run(&mut db, "INSERT INTO fk VALUES (-1.5, 5)");
    run(&mut db, "INSERT INTO fk SELECT f64 'Infinity', 6");
    db
}

/// As `float64_pk_table_db`, for a `f32` PRIMARY KEY (the 4-byte `float-order-preserving` key §2.8).
fn float32_pk_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE fk (k f32 PRIMARY KEY, v i32)");
    run(&mut db, "INSERT INTO fk VALUES (1.5, 1)");
    run(&mut db, "INSERT INTO fk SELECT f32 '-Infinity', 2");
    run(&mut db, "INSERT INTO fk VALUES (0.0, 3)");
    run(&mut db, "INSERT INTO fk SELECT f32 'NaN', 4");
    run(&mut db, "INSERT INTO fk VALUES (-1.5, 5)");
    run(&mut db, "INSERT INTO fk SELECT f32 'Infinity', 6");
    db
}

/// A table with a date column (type code 16) — the 4-byte i32 day-count value-codec branch (the
/// same int-be-signflip body as i32). A positive date, a pre-1970 negative one, a BC-era one,
/// the −infinity/+infinity sentinels (i32::MIN/MAX), and a NULL. The bare-string literals adapt to
/// the date column. PK stays i32. (spec/design/date.md)
fn date_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, d date)");
    run(&mut db, "INSERT INTO t VALUES (1, '2024-01-15')");
    run(&mut db, "INSERT INTO t VALUES (2, '1969-12-31')");
    run(&mut db, "INSERT INTO t VALUES (3, '0044-03-15 BC')");
    run(&mut db, "INSERT INTO t VALUES (4, '-infinity')");
    run(&mut db, "INSERT INTO t VALUES (5, 'infinity')");
    run(&mut db, "INSERT INTO t VALUES (6, NULL)");
    db
}

/// A composite TYPE defined + persisted (v9) AND used by a column with stored values (S3): pins
/// the recursive value codec — the null bitmap, a present-field body, and a NULL field's
/// zero-byte omission (row 2's `zip`) — spec/design/composite.md §4.
fn composite_type_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TYPE addr AS (street text NOT NULL, zip i32)",
    );
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, home addr DEFAULT ROW('Elm', 1))",
    );
    run(&mut db, "INSERT INTO t VALUES (1, ROW('Main', 90210))");
    run(&mut db, "INSERT INTO t VALUES (2, ROW('Oak', NULL))");
    db
}

/// Timestamp precision and interval qualifier typmods (v43 — spec/design/timestamp.md §8,
/// interval.md §6.1): the temporal typmod slot on columns and composite fields; stored values are
/// rounded/cut on INSERT. Must match `spec/fileformat/verify.rb`'s `TEMPORAL_TYPMOD_TABLE`.
fn temporal_typmod_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TYPE stamp AS (at timestamp(1), d interval minute)",
    );
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, ts timestamp(3), tz timestamptz(0), \
         iv interval day to second(2))",
    );
    run(
        &mut db,
        "CREATE TABLE u (id i32 PRIMARY KEY, iy interval year, ip interval(4))",
    );
    run(&mut db, "CREATE TABLE v (id i32 PRIMARY KEY, s stamp)");
    run(
        &mut db,
        "INSERT INTO t VALUES (1, '2024-01-01 12:00:00.1234', '2024-01-01 12:00:00.4+00', \
         '1 day 02:03:04.567'), (2, NULL, NULL, NULL)",
    );
    run(
        &mut db,
        "INSERT INTO u VALUES (1, '2 years 5 months', '1.23449'), (2, NULL, NULL)",
    );
    run(
        &mut db,
        "INSERT INTO v VALUES (1, ROW('2024-01-01 12:00:00.05', '3 minutes 20 seconds')), \
         (2, NULL)",
    );
    db
}

/// A composite-TYPED column used as the PRIMARY KEY (the third container key,
/// `composite-field-slots`, encoding.md §2.15 / composite.md §6) — distinct from the multi-column
/// `composite_pk_table` (a flat tuple of scalars). The stored key is the per-field §2.2 nullable
/// slots: `0x00`‖text(street) then `0x00`‖i32(zip). Rows are INSERTed in ascending composite-key
/// order (lexicographic — street, then zip breaking the 'Main' tie); the tree shape is
/// insertion-order sensitive.
fn composite_key_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TYPE addr AS (street text NOT NULL, zip i32 NOT NULL)",
    );
    run(
        &mut db,
        "CREATE TABLE t (id i32, home addr, PRIMARY KEY (home))",
    );
    run(&mut db, "INSERT INTO t VALUES (1, ROW('', -1))");
    run(&mut db, "INSERT INTO t VALUES (2, ROW('Elm', 100))");
    run(&mut db, "INSERT INTO t VALUES (3, ROW('Main', 5))");
    run(&mut db, "INSERT INTO t VALUES (4, ROW('Main', 90210))");
    db
}

/// Function definitions (format v76, catalog group 11, spec/fileformat/format.md *Function entry*;
/// builtin-registration.md D12): an unnamed-parameter definition over int64_add, one with named
/// parameters, a domain-typed parameter and a constant DEFAULT over int32_add, and one with an
/// expression DEFAULT over text_upper; the table uses the domain.
fn function_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE DOMAIN posint AS i32 CHECK (VALUE > 0)");
    run(
        &mut db,
        "CREATE FUNCTION my_add(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_add'",
    );
    run(
        &mut db,
        "CREATE FUNCTION dbl(a posint, b i32 DEFAULT 1) RETURNS i32 LANGUAGE internal AS 'int32_add'",
    );
    run(
        &mut db,
        "CREATE FUNCTION shout(s text DEFAULT 'x' || 'y') RETURNS text LANGUAGE internal AS 'text_upper' IMMUTABLE",
    );
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, n posint)");
    run(&mut db, "INSERT INTO t VALUES (1, 2)");
    run(&mut db, "INSERT INTO t VALUES (2, NULL)");
    db
}

/// The `my_add(i64,i64)` function entry body in `function_table.jed` (format.md *Function entry*):
/// name, two unnamed i64 parameters (flags 0), result i64, returns byte 0, kernel int64_add,
/// version 0.
const MY_ADD_ENTRY: &[u8] =
    b"\x00\x06my_add\x00\x02\x00\x00\x03i64\x00\x00\x03i64\x00\x03i64\x00\x00\x09int64_add\x00\x00\x00\x00";

/// A corrupt function entry is `XX001` at load: unknown flag bits, a body that ends early, a key
/// that is not the definition's, or a type no catalog names.
#[test]
fn function_entry_corruption_is_rejected() {
    let patched = |patch: &[(usize, u8)]| {
        let mut image = fixture("function_table.jed");
        let at = image
            .windows(MY_ADD_ENTRY.len())
            .position(|bytes| bytes == MY_ADD_ENTRY)
            .expect("locate the my_add entry");
        for &(offset, byte) in patch {
            image[at + offset] = byte;
        }
        let page_start = at / GOLDEN_PAGE_SIZE as usize * GOLDEN_PAGE_SIZE as usize;
        refresh_test_page_crc(&mut image, page_start);
        image
    };
    for (what, patch) in [
        ("an unknown parameter flag", (12, 0x08)),
        ("a parameter name flag with no name", (12, 0x02)),
        ("a parameter count past the body", (11, 0x09)),
        ("a key that is not the definition's", (4, b'x')),
        ("an unknown parameter type", (15, b'x')),
    ] {
        match Database::from_image(&patched(&[patch]), golden_env()) {
            Ok(_) => panic!("{what}: must be rejected"),
            Err(error) => assert_eq!(error.code(), "XX001", "{what}: {}", error.message()),
        }
    }
    let mut db = Database::from_image(&patched(&[]), golden_env())
        .unwrap_or_else(|e| panic!("unpatched function_table.jed: {}", e.message()))
        .session(SessionOptions::default())
        .unwrap();
    assert_eq!(
        query_rows(&mut db, "SELECT my_add(1, 2), dbl(2), shout()"),
        vec![vec![
            Value::Int(3),
            Value::Int(3),
            Value::Text("XY".to_string())
        ]]
    );
}

/// The environment `operator_table.jed` is built and read in: `golden_env`, which registers the
/// int64-class host type `cents` and the function `cent_val(cents) → i64` backing the file's cast.
fn operator_golden_env() -> jed::Environment {
    golden_env()
}

/// Operator, aggregate and cast definitions (format v77–v78, catalog groups 12–14,
/// spec/fileformat/format.md *Operator entry*, *Aggregate entry*, *Cast entry*): a binary operator
/// with a commutator, a prefix operator, an aggregate without and one with a final function and an
/// initial condition, one over * and one with a moving implementation, a moving initial condition
/// and a combine function, a hypothetical-set ordered-set aggregate, a kernel aggregate over the host
/// type, and an assignment cast over a host function.
fn operator_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: operator_golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    for sql in [
        "CREATE FUNCTION add8(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_add'",
        "CREATE FUNCTION neg8(i64) RETURNS i64 LANGUAGE internal AS 'int64_neg'",
        "CREATE FUNCTION sub8(i64, i64) RETURNS i64 LANGUAGE internal AS 'int64_sub'",
        "CREATE OPERATOR ### (FUNCTION = add8, LEFTARG = i64, RIGHTARG = i64, COMMUTATOR = ###)",
        "CREATE OPERATOR !! (FUNCTION = neg8, RIGHTARG = i64)",
        "CREATE AGGREGATE s1(i64) (SFUNC = add8, STYPE = i64)",
        "CREATE AGGREGATE s2(i64) (SFUNC = add8, STYPE = i64, FINALFUNC = neg8, INITCOND = '10')",
        "CREATE AGGREGATE s0(*) (SFUNC = neg8, STYPE = i64, INITCOND = '1')",
        "CREATE AGGREGATE s3(i64) (SFUNC = add8, STYPE = i64, COMBINEFUNC = add8, MSFUNC = add8, MINVFUNC = sub8, MSTYPE = i64, MFINALFUNC = neg8, MINITCOND = '0')",
        "CREATE AGGREGATE s4(i64 ORDER BY i64) (SFUNC = add8, STYPE = i64, FINALFUNC = add8, INITCOND = '0', HYPOTHETICAL)",
        "CREATE AGGREGATE s5(cents) (KERNEL = 'int64_sum')",
        "CREATE CAST (cents AS i64) WITH FUNCTION cent_val(cents) AS ASSIGNMENT",
        "CREATE TABLE t (id i32 PRIMARY KEY, n i64, CONSTRAINT sum_ok CHECK (add8(n, n) = (n ### n)))",
        "INSERT INTO t VALUES (1, 2)",
    ] {
        run(&mut db, sql);
    }
    db
}

/// The entries' bodies in `operator_table.jed`. `###(i64,i64)`: symbol, left, right, function add8,
/// commutator ###, no negator, restrict opaque.
const HASH_OPER_ENTRY: &[u8] =
    b"\x00\x03###\x00\x03i64\x00\x03i64\x00\x04add8\x00\x03###\x00\x00\x00";
/// `s2(i64)`: name, one argument i64, sfunc add8, stype i64, finalfunc neg8, flags 1, initcond "10".
const S2_AGG_ENTRY: &[u8] =
    b"\x00\x02s2\x00\x01\x00\x03i64\x00\x04add8\x00\x03i64\x00\x04neg8\x01\x00\x00\x00\x0210";
/// `s0()`: name, no arguments, sfunc neg8, stype i64, no finalfunc, flags 1, initcond "1".
const S0_AGG_ENTRY: &[u8] =
    b"\x00\x02s0\x00\x00\x00\x04neg8\x00\x03i64\x00\x00\x01\x00\x00\x00\x011";
/// `s3(i64)`: name, one argument i64, sfunc add8, stype i64, no finalfunc, flags 2|4|8, the moving
/// add8, sub8, i64, neg8, minitcond "0", combinefunc add8.
const S3_AGG_ENTRY: &[u8] = b"\x00\x02s3\x00\x01\x00\x03i64\x00\x04add8\x00\x03i64\x00\x00\x0e\
\x00\x04add8\x00\x04sub8\x00\x03i64\x00\x04neg8\x00\x00\x00\x010\x00\x04add8";
/// `s4(i64 ORDER BY i64)`: name, two arguments i64 i64, sfunc add8, stype i64, finalfunc add8,
/// flags 1|16|32 (initcond, ordered-set, hypothetical), initcond "0", one direct argument.
const S4_AGG_ENTRY: &[u8] = b"\x00\x02s4\x00\x02\x00\x03i64\x00\x03i64\x00\x04add8\x00\x03i64\x00\x04add8\x31\x00\x00\x00\x010\x00\x01";
/// `x(i64 ORDER BY i64) (… FINALFUNC = fin, FINALFUNC_EXTRA)`: flags 16|64 (ordered-set,
/// finalfunc_extra), one direct argument.
const X_AGG_ENTRY: &[u8] =
    b"\x00\x01x\x00\x02\x00\x03i64\x00\x03i64\x00\x04add8\x00\x03i64\x00\x03fin\x50\x00\x01";
/// `s5(cents)`: name, one argument cents, empty sfunc, stype and finalfunc, flags 128 (kernel), the
/// kernel int64_sum.
const S5_AGG_ENTRY: &[u8] =
    b"\x00\x02s5\x00\x01\x00\x05cents\x00\x00\x00\x00\x00\x00\x80\x00\x09int64_sum";
/// `cents,i64`: source, target, function cent_val, context assignment.
const CENTS_CAST_ENTRY: &[u8] = b"\x00\x05cents\x00\x03i64\x00\x08cent_val\x01";

#[test]
fn definition_entry_bodies() {
    let oper = jed::executor::OperDef {
        name: "###".into(),
        left: "i64".into(),
        right: "i64".into(),
        function: "add8".into(),
        commutator: "###".into(),
        negator: String::new(),
        restrict: jed::host_type::Selectivity::Opaque,
    };
    assert_eq!(jed::format::oper_entry_body(&oper), HASH_OPER_ENTRY);
    let agg = jed::executor::AggDef {
        name: "s2".into(),
        args: vec!["i64".into()],
        sfunc: "add8".into(),
        stype: "i64".into(),
        finalfunc: "neg8".into(),
        initcond: Some("10".into()),
        ..Default::default()
    };
    assert_eq!(jed::format::agg_entry_body(&agg), S2_AGG_ENTRY);
    let star = jed::executor::AggDef {
        name: "s0".into(),
        sfunc: "neg8".into(),
        stype: "i64".into(),
        initcond: Some("1".into()),
        ..Default::default()
    };
    assert_eq!(jed::format::agg_entry_body(&star), S0_AGG_ENTRY);
    let moving = jed::executor::AggDef {
        name: "s3".into(),
        args: vec!["i64".into()],
        sfunc: "add8".into(),
        stype: "i64".into(),
        msfunc: "add8".into(),
        minvfunc: "sub8".into(),
        mstype: "i64".into(),
        mfinalfunc: "neg8".into(),
        minitcond: Some("0".into()),
        combinefunc: "add8".into(),
        ..Default::default()
    };
    assert_eq!(jed::format::agg_entry_body(&moving), S3_AGG_ENTRY);
    let hypo = jed::executor::AggDef {
        name: "s4".into(),
        args: vec!["i64".into(), "i64".into()],
        sfunc: "add8".into(),
        stype: "i64".into(),
        finalfunc: "add8".into(),
        initcond: Some("0".into()),
        ordered_set: true,
        num_direct: 1,
        hypothetical: true,
        ..Default::default()
    };
    assert_eq!(jed::format::agg_entry_body(&hypo), S4_AGG_ENTRY);
    let extra = jed::executor::AggDef {
        name: "x".into(),
        args: vec!["i64".into(), "i64".into()],
        sfunc: "add8".into(),
        stype: "i64".into(),
        finalfunc: "fin".into(),
        ordered_set: true,
        num_direct: 1,
        final_extra: true,
        ..Default::default()
    };
    assert_eq!(jed::format::agg_entry_body(&extra), X_AGG_ENTRY);
    match jed::format::decode_agg_entry("x(i64,i64)", X_AGG_ENTRY) {
        Ok(back) => assert_eq!(back, extra, "FINALFUNC_EXTRA aggregate entry decodes"),
        Err(e) => panic!("FINALFUNC_EXTRA aggregate entry: {}", e.message()),
    }
    let kernel = jed::executor::AggDef {
        name: "s5".into(),
        args: vec!["cents".into()],
        kernel: "int64_sum".into(),
        ..Default::default()
    };
    assert_eq!(jed::format::agg_entry_body(&kernel), S5_AGG_ENTRY);
    match jed::format::decode_agg_entry("s5(cents)", S5_AGG_ENTRY) {
        Ok(back) => assert_eq!(back, kernel, "kernel aggregate entry decodes"),
        Err(e) => panic!("kernel aggregate entry: {}", e.message()),
    }
    let cast = jed::executor::CastDef {
        source: "cents".into(),
        target: "i64".into(),
        function: "cent_val".into(),
        context: jed::host_type::CastContext::Assignment,
    };
    assert_eq!(jed::format::cast_entry_body(&cast), CENTS_CAST_ENTRY);
    let image = fixture("operator_table.jed");
    for e in [
        HASH_OPER_ENTRY,
        S2_AGG_ENTRY,
        S0_AGG_ENTRY,
        S3_AGG_ENTRY,
        S4_AGG_ENTRY,
        S5_AGG_ENTRY,
        CENTS_CAST_ENTRY,
    ] {
        assert!(
            image.windows(e.len()).any(|bytes| bytes == e),
            "operator_table.jed holds no entry {e:?}"
        );
    }
}

/// A corrupt operator, aggregate or cast entry is `XX001` at load: an unknown selectivity class,
/// flag bit or context, a body that ends early or runs past its fields, or a key that is not the
/// definition's.
#[test]
fn definition_entry_corruption_is_rejected() {
    let patched = |entry: &[u8], patch: &[(usize, u8)]| {
        let mut image = fixture("operator_table.jed");
        let at = image
            .windows(entry.len())
            .position(|bytes| bytes == entry)
            .expect("locate the entry");
        for &(offset, byte) in patch {
            image[at + offset] = byte;
        }
        let page_start = at / GOLDEN_PAGE_SIZE as usize * GOLDEN_PAGE_SIZE as usize;
        refresh_test_page_crc(&mut image, page_start);
        image
    };
    let cases: Vec<(&str, &[u8], Vec<(usize, u8)>)> = vec![
        (
            "an unknown selectivity class",
            HASH_OPER_ENTRY,
            vec![(28, 3)],
        ),
        (
            "an operator key that is not the definition's",
            HASH_OPER_ENTRY,
            vec![(2, b'@')],
        ),
        (
            "an operator field past the body",
            HASH_OPER_ENTRY,
            vec![(27, 9)],
        ),
        ("an unknown aggregate flag bit", S2_AGG_ENTRY, vec![(28, 3)]),
        (
            "an aggregate body past its fields",
            S2_AGG_ENTRY,
            vec![(28, 0)],
        ),
        (
            "an aggregate key that is not the definition's",
            S2_AGG_ENTRY,
            vec![(3, b'3')],
        ),
        (
            "an unknown aggregate flag bit (v78)",
            S3_AGG_ENTRY,
            vec![(24, 0x1e)],
        ),
        (
            "a moving initial condition without a moving implementation",
            S3_AGG_ENTRY,
            vec![(24, 0x0c)],
        ),
        (
            "a moving field past the body",
            S3_AGG_ENTRY,
            vec![(26, 0x40)],
        ),
        (
            "a combine function past the body",
            S3_AGG_ENTRY,
            vec![(54, 9)],
        ),
        (
            "a star aggregate's key given an argument",
            S0_AGG_ENTRY,
            vec![(5, 1)],
        ),
        ("an unknown cast context", CENTS_CAST_ENTRY, vec![(22, 3)]),
        (
            "a cast key that is not the definition's",
            CENTS_CAST_ENTRY,
            vec![(9, b'u')],
        ),
        (
            "the kernel flag beside another flag (v82)",
            S4_AGG_ENTRY,
            vec![(33, 0xb1)],
        ),
        (
            "a kernel aggregate with a transition function",
            S5_AGG_ENTRY,
            vec![(14, 1)],
        ),
        (
            "a kernel aggregate with another flag",
            S5_AGG_ENTRY,
            vec![(19, 0x81)],
        ),
        (
            "a kernel aggregate with an empty kernel",
            S5_AGG_ENTRY,
            vec![(21, 0)],
        ),
        ("a kernel past the body", S5_AGG_ENTRY, vec![(21, 10)]),
        (
            "a hypothetical aggregate that is not ordered-set",
            S4_AGG_ENTRY,
            vec![(33, 0x21), (39, 0), (40, 0)],
        ),
        (
            "an ordered-set aggregate without an aggregated argument",
            S4_AGG_ENTRY,
            vec![(40, 2)],
        ),
        (
            "an ordered-set aggregate's fields past the body",
            S4_AGG_ENTRY,
            vec![(33, 0x10)],
        ),
    ];
    for (what, entry, patch) in cases {
        match Database::from_image(&patched(entry, &patch), operator_golden_env()) {
            Ok(_) => panic!("{what}: must be rejected"),
            Err(error) => assert_eq!(error.code(), "XX001", "{what}: {}", error.message()),
        }
    }
    let mut db = Database::from_image(&patched(HASH_OPER_ENTRY, &[]), operator_golden_env())
        .unwrap_or_else(|e| panic!("unpatched operator_table.jed: {}", e.message()))
        .session(SessionOptions::default())
        .unwrap();
    assert_eq!(
        query_rows(
            &mut db,
            "SELECT 1 ### 2, !! 3, (SELECT s1(n) FROM t), (SELECT s2(n) FROM t), \
             CAST('3'::cents AS i64), (SELECT s0(*) FROM t), (SELECT s3(n) FROM t), \
             (SELECT s3(n) OVER (ROWS BETWEEN CURRENT ROW AND CURRENT ROW) FROM t), \
             (SELECT s4(5) WITHIN GROUP (ORDER BY n) FROM t), s5('3'::cents)::i64"
        ),
        vec![vec![
            Value::Int(3),
            Value::Int(-3),
            Value::Int(2),
            Value::Int(-12),
            Value::Int(3),
            Value::Int(-1),
            Value::Int(2),
            Value::Int(-2),
            Value::Int(7),
            Value::Int(3)
        ]]
    );
}

/// A file opens in an environment without a definition's function: the definition stays in the
/// catalog (jed_casts lists it) and SQL finds no such cast; the operators and aggregates over its
/// definitions still work.
#[test]
fn definition_without_its_function() {
    let mut db = Database::from_image(&fixture("operator_table.jed"), golden_env_with(false))
        .unwrap_or_else(|e| panic!("load operator_table.jed: {}", e.message()))
        .session(SessionOptions::default())
        .unwrap();
    assert_eq!(
        query_rows(
            &mut db,
            "SELECT 1 ### 2, (SELECT s2(n) FROM t), (SELECT count(*) FROM jed_casts)"
        ),
        vec![vec![Value::Int(3), Value::Int(-12), Value::Int(1)]]
    );
    match db.query_outcome("SELECT CAST('3'::cents AS i64)", &[]) {
        Ok(_) => panic!("a cast whose function is missing must fail"),
        Err(error) => assert_eq!(error.code(), "42846", "{}", error.message()),
    }
}

/// Domains (format v58, spec/design/domain.md §7): a domain PRIMARY KEY over a domain, a domain column
/// with an expression DEFAULT, a varchar(5) domain with a "C" collation, an array of a domain, a
/// domain over an array of a domain, and a composite with domain-typed fields.
fn domain_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE DOMAIN posint AS i32 CHECK (VALUE > 0)");
    run(
        &mut db,
        "CREATE DOMAIN small AS posint NOT NULL DEFAULT 1 CONSTRAINT lt100 CHECK (VALUE < 100)",
    );
    run(
        &mut db,
        "ALTER DOMAIN small ADD CONSTRAINT nv CHECK (VALUE <> 50) NOT VALID",
    );
    run(&mut db, "CREATE DOMAIN code AS varchar(5) COLLATE \"C\"");
    run(
        &mut db,
        "CREATE DOMAIN posints AS posint[] CHECK (cardinality(VALUE) < 4)",
    );
    run(&mut db, "CREATE TYPE pt AS (x posint, ys posint[])");
    run(
        &mut db,
        "CREATE TABLE t (id small PRIMARY KEY, n posint DEFAULT 5, c code, ps posint[], arr posints, p pt)",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES (1, 2, 'ab', '{1,2}', '{3}', ROW(4, '{5}'))",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES (2, NULL, NULL, NULL, NULL, NULL)",
    );
    db
}

/// Array element typmods (format v59, spec/design/array.md §13): every element descriptor carries
/// its scalar's typmod slot — on array columns, a composite's array field, and a domain's array base;
/// a `dn[]` column takes its domain's typmod. Values are coerced on INSERT.
/// v60 `bpchar` (spec/design/bpchar.md §8): a `char(4)` PRIMARY KEY (the key strips the padding,
/// the row keeps it), a `char(3)` column, an unbounded `bpchar`, a `char(2)[]` and a composite with a
/// `char(3)` field. Must match `spec/fileformat/verify.rb`'s `BPCHAR_TABLE`.
fn bpchar_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TYPE pc AS (f char(3), g bpchar)");
    run(
        &mut db,
        "CREATE TABLE t (code char(4) PRIMARY KEY, c character(3), b bpchar, tags char(2)[], p pc)",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES ('zz', 'abc', NULL, '{}', ROW(NULL, NULL)), \
         ('a', 'x', 'free  ', '{a,bc}', ROW('ab', 'y ')), ('b c', NULL, 'y', NULL, NULL)",
    );
    db
}

/// v66 `time` (spec/fileformat/verify.rb TIME_TABLE, spec/design/time.md §5): a time primary key, a
/// time(3) column, a time(2)[] column, and a composite with time(0) / time fields.
fn time_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TYPE span AS (starts time(0), ends time)");
    run(
        &mut db,
        "CREATE TABLE t (k time PRIMARY KEY, a time(3), tags time(2)[])",
    );
    run(&mut db, "CREATE TABLE v (id i32 PRIMARY KEY, s span)");
    run(
        &mut db,
        "INSERT INTO t VALUES ('00:00', '12:34:56.1234', '{10:00:00.123,NULL}'), \
         ('01:02:03.5', NULL, NULL), ('24:00', '23:59:59.9996', '{}')",
    );
    run(
        &mut db,
        "INSERT INTO v VALUES (1, ROW('09:00:00.5', '10:30')), (2, NULL)",
    );
    db
}

/// v61 wide and signed-scale `numeric(p,s)` (spec/fileformat/verify.rb DECIMAL_WIDE_TABLE): 16-byte
/// slots at ±(10^38 − 1) and the 2^63/2^64 edges, negative and above-precision scales in slots, a
/// variable-width numeric(39,2), and signed-scale typmods on a composite field, an array element and
/// a domain. Integer literals past i64 are written as decimals (`.0`).
fn decimal_wide_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: 1024,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TYPE c AS (h numeric(4,-1), hs numeric(3,-2)[])",
    );
    run(&mut db, "CREATE DOMAIN dw AS numeric(20,-1)");
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, a numeric(38,0), b numeric(38,10), d numeric(25,-3), \
         h numeric(3,-2), f numeric(2,5), v numeric(39,2))",
    );
    run(&mut db, "CREATE TABLE u (id i32 PRIMARY KEY, x c, g dw)");
    let n38 = "9".repeat(38);
    let b = format!("{}.{}", "9".repeat(28), "9".repeat(10));
    let d = format!("{}000.0", "9".repeat(25));
    let v = format!("{}.99", "9".repeat(37));
    run(
        &mut db,
        &format!(
            "INSERT INTO t VALUES (1, {n38}.0, {b}, {d}, 99900, 0.00099, {v}), \
             (2, -{n38}.0, -{b}, -{d}, -99900, -0.00099, -{v}), (3, 0, 0, 0, 0, 0, 0), \
             (4, 1, 0.0000000001, 1000, 100, 0.00001, 0.01), (5, NULL, NULL, NULL, NULL, NULL, NULL), \
             (6, 18446744073709551616.0, -9223372036854775808.5, -18446744073709551615000.0, -100, \
              -0.00001, 1.5), \
             (7, -9223372036854775809.0, 18446744073709551615.0000000001, 9223372036854775807000.0, NULL, \
              0, NULL)"
        ),
    );
    run(
        &mut db,
        "INSERT INTO u VALUES (1, ROW(12345, ARRAY[12345, NULL]), 123456789012345678904.0), \
         (2, NULL, NULL)",
    );
    db
}

fn array_typmod_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TYPE c AS (xs decimal(4,1)[])");
    run(&mut db, "CREATE DOMAIN dn AS decimal(3,1)");
    run(&mut db, "CREATE DOMAIN da AS varchar(2)[]");
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, n decimal(5,2)[], v varchar(3)[])",
    );
    run(
        &mut db,
        "CREATE TABLE z (id i32 PRIMARY KEY, p decimal[], s text[])",
    );
    run(
        &mut db,
        "CREATE TABLE u (id i32 PRIMARY KEY, ts timestamp(2)[], tz timestamptz(0)[], \
         iv interval day to second(1)[])",
    );
    run(
        &mut db,
        "CREATE TABLE w (id i32 PRIMARY KEY, x c, a dn[], b da)",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES (1, '{{1.25,NULL},{3,4.5}}', '{ab,\"xyz  \"}'), (2, NULL, NULL)",
    );
    run(
        &mut db,
        "INSERT INTO z VALUES (1, '{1.5}', '{a}'), (2, NULL, NULL)",
    );
    run(
        &mut db,
        "INSERT INTO u VALUES (1, '{\"2024-01-01 12:00:00.125\"}', \
         '{\"2024-01-01 12:00:00.5+00\"}', '{\"1 day 02:03:04.56\"}'), (2, NULL, NULL, NULL)",
    );
    run(
        &mut db,
        "INSERT INTO w VALUES (1, ROW('{1.25,NULL}'), '{1.25}', '{\"ab  \",cd}'), \
         (2, NULL, NULL, NULL)",
    );
    db
}

/// Enum types (format v57, spec/design/enum.md): an enum PRIMARY KEY, an enum[] column, a composite
/// with an enum field, and an enum column with an expression DEFAULT. `meh` is added BEFORE 'ok', so
/// its sort key is the two-byte midpoint `80 80`. Rows are INSERTed in key order.
fn enum_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')");
    run(&mut db, "ALTER TYPE mood ADD VALUE 'meh' BEFORE 'ok'");
    run(&mut db, "CREATE TYPE mood_note AS (m mood, n i32)");
    run(
        &mut db,
        "CREATE TABLE t (m mood PRIMARY KEY, ms mood[], note mood_note, d mood DEFAULT 'ok')",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES ('sad', '{ok,meh}', ROW('happy', 1), 'ok')",
    );
    run(
        &mut db,
        "INSERT INTO t VALUES ('meh', NULL, ROW(NULL, 2), NULL)",
    );
    run(&mut db, "INSERT INTO t VALUES ('ok', '{}', NULL, 'sad')");
    run(
        &mut db,
        "INSERT INTO t VALUES ('happy', '{happy,NULL,sad}', ROW('ok', NULL), 'happy')",
    );
    db
}

/// A composite type used as an array ELEMENT type (array-of-composite, array.md §12 AC1): the
/// catalog array-column entry carries a composite element descriptor (`element_type_code` 14 +
/// "addr") and the value body recurses (an array body whose elements are composite bodies). Row 2's
/// element has a NULL `zip` field (the composite null-bitmap inside an element); row 3 mixes a
/// present composite element with a NULL element (the array HAS_NULLS bitmap).
fn array_composite_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TYPE addr AS (street text NOT NULL, zip i32)",
    );
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, items addr[])");
    run(
        &mut db,
        "INSERT INTO t VALUES (1, '{\"(Main,90210)\",\"(Side,5)\"}')",
    );
    run(&mut db, "INSERT INTO t VALUES (2, '{\"(Oak,)\"}')");
    run(&mut db, "INSERT INTO t VALUES (3, '{\"(A,1)\",NULL}')");
    run(&mut db, "INSERT INTO t VALUES (4, '{}')");
    run(&mut db, "INSERT INTO t VALUES (5, NULL)");
    db
}

/// A composite type with an array-typed FIELD (array.md §12 — the mirror of array-of-composite):
/// the catalog composite-type entry carries a code-15 array field (`element_type_code` 2 = i32)
/// and the value body recurses (a composite body whose `pts` field is an array body). Row 2 has an
/// empty array field `{}` (ndim 0); row 3 a NULL array field (the composite null-bitmap).
fn composite_array_field_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TYPE poly AS (name text, pts i32[])");
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, p poly)");
    run(&mut db, "INSERT INTO t VALUES (1, ROW('a', '{10,20,30}'))");
    run(&mut db, "INSERT INTO t VALUES (2, ROW('b', '{}'))");
    run(&mut db, "INSERT INTO t VALUES (3, ROW('c', NULL))");
    db
}

/// A composite type with RANGE-typed fields (v41 — spec/design/composite.md §3): the catalog
/// composite-type entry carries code-17 range fields (`element_type_code` 2 = i32, 6 = decimal) and
/// the value body recurses (a composite body whose range fields are range bodies). Row 2 has the
/// empty range and a NULL numrange field; row 3 a NULL i32range field and an unbounded-lower numrange.
fn composite_range_field_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TYPE booking AS (room text, span i32range, amt numrange)",
    );
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, b booking)");
    run(
        &mut db,
        "INSERT INTO t VALUES (1, ROW('a', '[1,5)', '[1.5,2.25]'))",
    );
    run(&mut db, "INSERT INTO t VALUES (2, ROW('b', 'empty', NULL))");
    run(&mut db, "INSERT INTO t VALUES (3, ROW('c', NULL, '(,10)'))");
    db
}

/// Nested composite types (a field whose type is another composite, by name) used by a column
/// with a stored nested value (S3). `point` is created first (a referenced type must exist), but
/// the on-disk order is name-sorted (`line`, `point`) — `line` sorts BEFORE the `point` it
/// references, so the two-pass load (collect all, then resolve) is exercised; the row pins the
/// recursive value codec descending through a composite field.
fn nested_composite_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TYPE point AS (x i32 NOT NULL, y i32 NOT NULL)",
    );
    run(&mut db, "CREATE TYPE line AS (a point, b point)");
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, ln line)");
    run(
        &mut db,
        "INSERT INTO t VALUES (1, ROW(ROW(1, 2), ROW(3, 4)))",
    );
    db
}

/// Sequences (v12): two sequences — `s1` ascending, advanced 3 times (is_called, last_value 3),
/// `s2` descending/fresh with non-default cache + cycle — plus a one-row table, pinning the
/// sequence catalog entry (entry_kind 2) and the catalog emission order (sequences before tables).
fn sequence_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE SEQUENCE s1");
    run(&mut db, "SELECT nextval('s1')");
    run(&mut db, "SELECT nextval('s1')");
    run(&mut db, "SELECT nextval('s1')");
    run(
        &mut db,
        "CREATE SEQUENCE s2 INCREMENT BY -2 MINVALUE -100 MAXVALUE -1 CACHE 5 CYCLE",
    );
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)");
    run(&mut db, "INSERT INTO t VALUES (1, 10)");
    db
}

/// view_table (v38, check options v39): three `entry_kind = 5` view entries after the table entry,
/// in name order (`n`, `v`, `w`) — the frozen `*` expansion with a CASCADED check option, a
/// column-list rename with a view dependency and a LOCAL check option, and a table dependency with
/// zero columns and no check option. Must match the Ruby reference's VIEW_TABLE
/// (spec/fileformat/verify.rb), spec/design/views.md §3.
fn view_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (a i32 PRIMARY KEY, b text)");
    run(&mut db, "INSERT INTO t VALUES (1, 'x'), (2, 'y')");
    run(
        &mut db,
        "CREATE VIEW v AS SELECT * FROM t WHERE a > 0 WITH CHECK OPTION",
    );
    run(
        &mut db,
        "CREATE VIEW w (x) AS SELECT a FROM v WITH LOCAL CHECK OPTION",
    );
    run(&mut db, "CREATE VIEW n AS SELECT count(*) AS c FROM t");
    db
}

/// The `matview_table.jed` golden (format_version 63, spec/design/materialized-views.md §5): a
/// populated materialized view with a unique index, an unpopulated one, and a view over the first
/// (a `dep_kind 1` dependency). Must match the Ruby reference's MATVIEW_TABLE.
fn matview_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (a i32 PRIMARY KEY, b text)");
    run(
        &mut db,
        "INSERT INTO t VALUES (1, 'x'), (2, 'y'), (3, NULL)",
    );
    run(
        &mut db,
        "CREATE MATERIALIZED VIEW mv AS SELECT a, b FROM t WHERE a > 1",
    );
    run(&mut db, "CREATE UNIQUE INDEX mv_a ON mv (a)");
    run(
        &mut db,
        "CREATE MATERIALIZED VIEW mz AS SELECT * FROM t WITH NO DATA",
    );
    run(&mut db, "CREATE VIEW w AS SELECT a FROM mv");
    db
}

/// Loading `matview_table.jed` restores both materialized views: the rows, the populated state,
/// the index, and the view over one (materialized-views.md §5).
#[test]
fn matview_golden_reads_back() {
    let mut db = Database::from_image(&fixture("matview_table.jed"), golden_env())
        .unwrap_or_else(|e| panic!("load matview_table.jed: {}", e.message()))
        .session(SessionOptions::default())
        .unwrap();
    let text = |s: &str| Value::Text(s.to_string());
    assert_eq!(
        query_rows(
            &mut db,
            "SELECT name, definition, populated FROM jed_matviews ORDER BY name"
        ),
        vec![
            vec![
                text("mv"),
                text("select a , b from t where a > 1"),
                Value::Bool(true)
            ],
            vec![
                text("mz"),
                text("select \"t\" . \"a\" , \"t\" . \"b\" from t"),
                Value::Bool(false)
            ],
        ]
    );
    assert_eq!(
        query_rows(&mut db, "SELECT a FROM w ORDER BY a"),
        vec![vec![Value::Int(2)], vec![Value::Int(3)]]
    );
    assert_eq!(
        db.query_outcome("SELECT * FROM mz", &[])
            .unwrap_err()
            .code(),
        "55000"
    );
    assert_eq!(
        query_rows(
            &mut db,
            "SELECT name FROM jed_indexes WHERE table_name = 'mv'"
        ),
        vec![vec![text("mv_a")]]
    );
    run(&mut db, "REFRESH MATERIALIZED VIEW mz");
    assert_eq!(
        query_rows(&mut db, "SELECT count(*) FROM mz"),
        vec![vec![Value::Int(3)]]
    );
}

/// A view entry flagged `populated` but not `materialized` is corruption (`XX001`, format.md *A
/// materialized view*).
#[test]
fn matview_populated_without_materialized_is_rejected() {
    let mut image = fixture("matview_table.jed");
    // mz's entry ends with its definition, its one dependency (kind 0, "t", columns "a" and "b"),
    // check_option 0, and view_flags 4 (materialized, unpopulated).
    let ends = b"select \"t\" . \"a\" , \"t\" . \"b\" from t";
    let def_at = image
        .windows(ends.len())
        .position(|bytes| bytes == ends)
        .expect("locate mz's definition");
    let flags_at = def_at + ends.len() + 2 + 1 + 3 + 2 + 3 + 3 + 1;
    assert_eq!(image[flags_at], 4);
    image[flags_at] = 8;
    let page_start = flags_at / GOLDEN_PAGE_SIZE as usize * GOLDEN_PAGE_SIZE as usize;
    refresh_test_page_crc(&mut image, page_start);
    let error = match Database::from_image(&image, golden_env()) {
        Ok(_) => panic!("a populated view that is not materialized must be rejected"),
        Err(error) => error,
    };
    assert_eq!(error.code(), "XX001");
}

/// The `view_options_table.jed` golden (format_version 48, spec/design/views.md §6/§16): column
/// defaults, the view flags byte, sequence and type dependencies, and a view entry spanning catalog
/// pages.
fn view_options_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TYPE addr AS (street text, zip i32)");
    run(&mut db, "CREATE SEQUENCE s");
    run(&mut db, "CREATE TABLE t (a i32 PRIMARY KEY, b text)");
    run(
        &mut db,
        "CREATE VIEW d WITH (security_barrier, security_invoker) AS SELECT a, b, nextval('s') AS n, NULL::addr AS x FROM t",
    );
    run(
        &mut db,
        "ALTER VIEW d ALTER b SET DEFAULT 'z', ALTER a SET DEFAULT 1 + 1",
    );
    run(
        &mut db,
        "CREATE VIEW long_v AS SELECT 1 AS c1, 2 AS c2, 3 AS c3, 4 AS c4, 5 AS c5, 6 AS c6, 7 AS c7, 8 AS c8, 9 AS c9, 10 AS c10, 11 AS c11, 12 AS c12, 13 AS c13, 14 AS c14, 15 AS c15, 16 AS c16, 17 AS c17, 18 AS c18, 19 AS c19, 20 AS c20, 21 AS c21, 22 AS c22, 23 AS c23, 24 AS c24, 25 AS c25, 26 AS c26, 27 AS c27, 28 AS c28, 29 AS c29, 30 AS c30",
    );
    db
}

/// Loading `view_options_table.jed` restores the defaults, options, and the long view.
#[test]
fn view_options_golden_reads_back() {
    let mut db = Database::from_image(&fixture("view_options_table.jed"), golden_env())
        .unwrap_or_else(|e| panic!("load view_options_table.jed: {}", e.message()))
        .session(SessionOptions::default())
        .unwrap();
    let text = |s: &str| Value::Text(s.to_string());
    assert_eq!(
        query_rows(
            &mut db,
            "SELECT name, security_barrier, security_invoker FROM jed_views ORDER BY name"
        ),
        vec![
            vec![text("d"), Value::Bool(true), Value::Bool(true)],
            vec![text("long_v"), Value::Bool(false), Value::Bool(false)],
        ]
    );
    assert_eq!(
        query_rows(
            &mut db,
            "SELECT name, column_default FROM jed_columns WHERE table_name = 'd' ORDER BY ordinal"
        ),
        vec![
            vec![text("a"), text("1 + 1")],
            vec![text("b"), text("'z'")],
            vec![text("n"), Value::Null],
            vec![text("x"), Value::Null],
        ]
    );
    assert_eq!(
        query_rows(&mut db, "SELECT c30 FROM long_v"),
        vec![vec![Value::Int(30)]]
    );
}

fn query_rows(db: &mut Session, sql: &str) -> Vec<Vec<Value>> {
    match db
        .query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()))
    {
        jed::Outcome::Query { rows, .. } => rows,
        other => panic!("expected rows from {sql:?}, got {other:?}"),
    }
}

/// Loading `view_table.jed` restores the three views: their stored text and columns, and reading
/// each one (spec/design/views.md §3/§4).
#[test]
fn view_golden_reads_back() {
    let mut db = Database::from_image(&fixture("view_table.jed"), golden_env())
        .unwrap_or_else(|e| panic!("load view_table.jed: {}", e.message()))
        .session(SessionOptions::default())
        .unwrap();
    let text = |s: &str| Value::Text(s.to_string());
    assert_eq!(
        query_rows(
            &mut db,
            "SELECT name, definition FROM jed_views ORDER BY name"
        ),
        vec![
            vec![text("n"), text("select count ( * ) as c from t")],
            vec![
                text("v"),
                text("select \"t\" . \"a\" , \"t\" . \"b\" from t where a > 0")
            ],
            vec![text("w"), text("select a from v")],
        ]
    );
    assert_eq!(
        query_rows(&mut db, "SELECT x FROM w ORDER BY x"),
        vec![vec![Value::Int(1)], vec![Value::Int(2)]]
    );
    assert_eq!(
        query_rows(&mut db, "SELECT c FROM n"),
        vec![vec![Value::Int(2)]]
    );
    assert_eq!(
        query_rows(
            &mut db,
            "SELECT name, check_option FROM jed_views ORDER BY name"
        ),
        vec![
            vec![text("n"), text("NONE")],
            vec![text("v"), text("CASCADED")],
            vec![text("w"), text("LOCAL")],
        ]
    );
}

/// A view entry's `check_option` byte outside 0–2 is corruption (`XX001`, format.md *View entry*).
#[test]
fn view_unknown_check_option_is_rejected() {
    let mut image = fixture("view_table.jed");
    // View n's entry ends with its one dependency (kind 0, "t", zero columns), then check_option 0.
    let ends = b"select count ( * ) as c from t";
    let def_at = image
        .windows(ends.len())
        .position(|bytes| bytes == ends)
        .expect("locate view n's definition");
    let option_at = def_at + ends.len() + 2 + 6; // after dep_count and the dependency
    assert_eq!(image[option_at], 0);
    image[option_at] = 3;
    let page_start = option_at / GOLDEN_PAGE_SIZE as usize * GOLDEN_PAGE_SIZE as usize;
    refresh_test_page_crc(&mut image, page_start);
    let error = match Database::from_image(&image, golden_env()) {
        Ok(_) => panic!("an unknown view check option must be rejected"),
        Err(error) => error,
    };
    assert_eq!(error.code(), "XX001");
}

/// A stored view definition this binary cannot parse is not corruption: the load keeps the view,
/// unparsed, and only a use of it is `XX003` (spec/design/unparsable-definitions.md §3.1).
#[test]
fn view_unparsable_definition_loads() {
    let mut image = fixture("view_table.jed");
    // Replace the `a` in `select a from v` with `(` so the definition no longer parses, keeping its
    // length.
    let pattern = b"select a from v";
    let at = image
        .windows(pattern.len())
        .position(|bytes| bytes == pattern)
        .expect("locate view w's definition");
    image[at + 7] = b'(';
    let page_start = at / GOLDEN_PAGE_SIZE as usize * GOLDEN_PAGE_SIZE as usize;
    refresh_test_page_crc(&mut image, page_start);
    let mut db = Database::from_image(&image, golden_env())
        .unwrap_or_else(|e| panic!("an unparsable view definition must load: {}", e.message()))
        .session(SessionOptions::default())
        .unwrap();
    let error = db.query_outcome("SELECT x FROM w", &[]).unwrap_err();
    assert_eq!(error.code(), "XX003");
    assert_eq!(
        query_rows(&mut db, "SELECT c FROM n"),
        vec![vec![Value::Int(2)]]
    );
}

/// The unparsable-definitions fixture loads, and serializing what was loaded reproduces it byte for
/// byte: an unparsed object's text, and the rest of its entry, are written back unchanged
/// (spec/design/unparsable-definitions.md §2).
#[test]
fn unparsable_definitions_round_trip() {
    for name in [
        "unparsable_definitions.jed",
        "unparsable_gist_expression.jed",
    ] {
        let image = fixture(name);
        let loaded = Database::from_image(&image, golden_env())
            .unwrap_or_else(|e| panic!("load {name}: {}", e.message()))
            .session(SessionOptions::default())
            .unwrap();
        assert_eq!(
            loaded.to_image(GOLDEN_PAGE_SIZE, 1).unwrap(),
            image,
            "{name}"
        );
    }
}

/// A dependency on a missing table is corruption (`XX001`): the loader checks every dependency
/// names an existing relation of its kind (format.md *View entry*).
#[test]
fn view_dangling_dependency_is_rejected() {
    let mut image = fixture("view_table.jed");
    // View n's dependency entry: kind 0, name "t" (u16 1), zero columns. Rename the dependency to
    // "u" (no such table).
    let pattern = [0u8, 0, 1, b't', 0, 0];
    let ends = b"select count ( * ) as c from t";
    let def_at = image
        .windows(ends.len())
        .position(|bytes| bytes == ends)
        .expect("locate view n's definition");
    let dep_at = def_at + ends.len() + 2; // after the u16 dep_count
    assert_eq!(&image[dep_at..dep_at + pattern.len()], &pattern);
    image[dep_at + 3] = b'u';
    let page_start = dep_at / GOLDEN_PAGE_SIZE as usize * GOLDEN_PAGE_SIZE as usize;
    refresh_test_page_crc(&mut image, page_start);
    let error = match Database::from_image(&image, golden_env()) {
        Ok(_) => panic!("a dangling view dependency must be rejected"),
        Err(error) => error,
    };
    assert_eq!(error.code(), "XX001");
}

/// serial_table (v13): the OWNED-sequence link (the has_owner flag bit + the owner table-name/
/// column-ordinal tail). The serial column id desugars to an i32 column that is NOT NULL (via the
/// PK) with an expression DEFAULT nextval('t_id_seq'), and an OWNED sequence t_id_seq created
/// alongside; one INSERT advances it once. Must match the Ruby reference's SERIAL_TABLE
/// (spec/fileformat/verify.rb), spec/design/sequences.md §12.
fn serial_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id serial PRIMARY KEY, v text)");
    run(&mut db, "INSERT INTO t (v) VALUES ('hello')");
    db
}

/// identity_table (v15): the two IDENTITY column flag bits (bit4 is_identity, bit5 identity_always)
/// for both kinds, atop the same serial-shaped owned-sequence bytes. `id` is GENERATED ALWAYS
/// (flags bit1+bit3+bit4+bit5), `n` is GENERATED BY DEFAULT (flags bit1+bit3+bit4); each gets an
/// owned default-i64 sequence + an expression DEFAULT nextval('<seq>'). One INSERT advances both.
/// Must match the Ruby reference's IDENTITY_TABLE (spec/fileformat/verify.rb), sequences.md §13.
fn identity_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (id int GENERATED ALWAYS AS IDENTITY PRIMARY KEY, \
         n int GENERATED BY DEFAULT AS IDENTITY, v text)",
    );
    run(&mut db, "INSERT INTO t (v) VALUES ('hi')");
    db
}

/// A reference-only COLLATION (v18 — entry_kind 3 metadata entry + per-column collations): the
/// vendored `unicode` collation (the real version-pinned CLDR-DUCET root, UCA/UCD 17.0.0) as the
/// per-database default (the `is_default` flag), a column with an explicit `COLLATE "unicode"` (flags
/// bit6 + name), an un-annotated column inheriting the default (bit6 + name), and an explicit
/// `COLLATE "C"` column (no collation, bit6 clear). `unicode` is NOT imported — it is vendored, and
/// its metadata entry is emitted because the schema references it. Must match the Ruby reference's
/// COLLATION_TABLE (spec/fileformat/verify.rb), spec/design/collation.md §5.
fn collation_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    db.set_default_collation("unicode").unwrap(); // vendored — no import
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, name text COLLATE \"unicode\", \
         plain text, byteorder text COLLATE \"C\")",
    );
    run(&mut db, "INSERT INTO t VALUES (1, 'a', 'b', 'z')");
    run(&mut db, "INSERT INTO t VALUES (2, 'z', 'a', 'a')");
    db
}

/// A collated text PRIMARY KEY + a collated secondary index (slice 1e, encoding.md §2.12): both keys
/// store the `unicode` UCA sort key, so the B-tree iterates in collation order. `unicode` is vendored
/// (not the default; its entry is emitted because the columns reference it). Must match the Ruby
/// reference's COLLATION_PK_TABLE.
fn collation_pk_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (name text COLLATE \"unicode\" PRIMARY KEY, tag text COLLATE \"unicode\")",
    );
    run(&mut db, "CREATE INDEX t_tag_idx ON t (tag)");
    // Inserted out of collation order; stored in collation order ('a' < 'z' by the sort key).
    run(&mut db, "INSERT INTO t VALUES ('z', 'a')");
    run(&mut db, "INSERT INTO t VALUES ('a', 'b')");
    db
}

// collation_array_table.jed (format v36): a collated text[] PRIMARY KEY + a collated text[]
// secondary index. Each present element of both keys stores its `unicode` sort key (encoding.md
// §2.14), so the rows are stored {a} < {a,Z} < {A} < {b}. Must match the Ruby reference's
// COLLATION_ARRAY_TABLE.
fn collation_array_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE TABLE t (k text[] COLLATE \"unicode\" PRIMARY KEY, tags text[] COLLATE \"unicode\")",
    );
    run(&mut db, "CREATE INDEX t_tags_idx ON t (tags)");
    // Inserted in collation key order — the tree shape the Ruby reference builds.
    run(&mut db, "INSERT INTO t VALUES ('{a}', NULL)");
    run(&mut db, "INSERT INTO t VALUES ('{a,Z}', '{a}')");
    run(&mut db, "INSERT INTO t VALUES ('{A}', '{b,NULL}')");
    run(&mut db, "INSERT INTO t VALUES ('{b}', '{z}')");
    db
}

/// WRITE side: serializing the in-memory database reproduces the golden byte-exactly.
#[test]
fn write_matches_goldens() {
    let cases: &[(&str, Builder)] = &[
        (
            "empty_db.jed",
            (|| {
                Database::create_memory(MemoryOptions {
                    environment: golden_env(),
                    ..Default::default()
                })
                .unwrap()
                .session(SessionOptions::default())
                .unwrap()
            }) as Builder,
        ),
        ("overflow_table.jed", overflow_table_db),
        ("compressed_table.jed", compressed_table_db),
        ("one_table_empty.jed", one_table_empty_db),
        ("row_count_table.jed", row_count_table_db),
        ("statistics_table.jed", statistics_table_db),
        ("statistics_terms_table.jed", statistics_terms_table_db),
        ("statistics_decimal_table.jed", statistics_decimal_table_db),
        ("pk_table.jed", pk_table_db),
        ("text_table.jed", text_table_db),
        ("varchar_table.jed", varchar_table_db),
        ("bool_table.jed", bool_table_db),
        ("bool_pk_table.jed", bool_pk_table_db),
        ("decimal_table.jed", decimal_table_db),
        ("decimal_fixed_table.jed", decimal_fixed_table_db),
        ("decimal_wide_table.jed", decimal_wide_table_db),
        ("compact_leaf_table.jed", compact_leaf_table_db),
        ("multiway_split.jed", multiway_split_db),
        ("bytea_table.jed", bytea_table_db),
        ("text_pk_table.jed", text_pk_table_db),
        ("bytea_pk_table.jed", bytea_pk_table_db),
        ("decimal_pk_table.jed", decimal_pk_table_db),
        ("uuid_table.jed", uuid_table_db),
        ("default_table.jed", default_table_db),
        ("default_expr_table.jed", default_expr_table_db),
        ("generated_table.jed", generated_table_db),
        ("generated_virtual_table.jed", generated_virtual_table_db),
        ("timestamp_table.jed", timestamp_table_db),
        ("timestamptz_table.jed", timestamptz_table_db),
        ("interval_table.jed", interval_table_db),
        ("interval_pk_table.jed", interval_pk_table_db),
        ("float64_table.jed", float64_table_db),
        ("float32_table.jed", float32_table_db),
        ("float64_pk_table.jed", float64_pk_table_db),
        ("float32_pk_table.jed", float32_pk_table_db),
        ("date_table.jed", date_table_db),
        ("nopk_table.jed", nopk_table_db),
        ("composite_pk_table.jed", composite_pk_table_db),
        ("check_table.jed", check_table_db),
        ("index_table.jed", index_table_db),
        ("unique_table.jed", unique_table_db),
        ("expr_index_table.jed", expr_index_table_db),
        ("partial_index_table.jed", partial_index_table_db),
        ("ordered_index_table.jed", ordered_index_table_db),
        ("timezone_index_table.jed", timezone_index_table_db),
        ("hostfunc_index_table.jed", hostfunc_index_table_db),
        ("hostfunc_check_table.jed", hostfunc_check_table_db),
        ("hostfunc_generated_table.jed", hostfunc_generated_table_db),
        (
            "hostfunc_generic_index_table.jed",
            hostfunc_generic_index_table_db,
        ),
        ("gin_array_table.jed", gin_array_table_db),
        ("gin_gap_table.jed", gin_gap_table_db),
        ("gin_uuid_table.jed", gin_uuid_table_db),
        ("gin_float_table.jed", gin_float_table_db),
        ("gin_interval_table.jed", gin_interval_table_db),
        ("gin_jsonb_table.jed", gin_jsonb_table_db),
        ("gin_multi_table.jed", gin_multi_table_db),
        ("gin_text_table.jed", gin_text_table_db),
        ("gin_decimal_bytea_table.jed", gin_decimal_bytea_table_db),
        ("fk_table.jed", fk_table_db),
        ("composite_type_table.jed", composite_type_table_db),
        ("temporal_typmod_table.jed", temporal_typmod_table_db),
        ("composite_key_table.jed", composite_key_table_db),
        ("enum_table.jed", enum_table_db),
        ("domain_table.jed", domain_table_db),
        ("function_table.jed", function_table_db),
        ("operator_table.jed", operator_table_db),
        ("set_function_table.jed", set_function_table_db),
        ("window_function_table.jed", window_function_table_db),
        ("array_typmod_table.jed", array_typmod_table_db),
        ("bpchar_table.jed", bpchar_table_db),
        ("time_table.jed", time_table_db),
        ("nested_composite_table.jed", nested_composite_table_db),
        ("sequence_table.jed", sequence_table_db),
        ("serial_table.jed", serial_table_db),
        ("identity_table.jed", identity_table_db),
        ("view_table.jed", view_table_db),
        ("matview_table.jed", matview_table_db),
        ("view_options_table.jed", view_options_table_db),
        ("array_table.jed", array_table_db),
        ("container_default_table.jed", container_default_table_db),
        ("varbytes_length_table.jed", varbytes_length_table_db),
        ("range_table.jed", range_table_db),
        ("range_pk_table.jed", range_pk_table_db),
        ("array_pk_table.jed", array_pk_table_db),
        ("gist_range_table.jed", gist_range_table_db),
        ("gist_scalar_table.jed", gist_scalar_table_db),
        ("gist_expression_table.jed", gist_expression_table_db),
        ("gist_exclude_table.jed", gist_exclude_table_db),
        ("exclude_followon_table.jed", exclude_followon_table_db),
        ("gist_followon_table.jed", gist_followon_table_db),
        ("array_composite_table.jed", array_composite_table_db),
        (
            "composite_array_field_table.jed",
            composite_array_field_table_db,
        ),
        (
            "composite_range_field_table.jed",
            composite_range_field_table_db,
        ),
        ("collation_table.jed", collation_table_db),
        ("collation_pk_table.jed", collation_pk_table_db),
        ("collation_array_table.jed", collation_array_table_db),
        ("json_table.jed", json_table_db),
        ("jsonb_table.jed", jsonb_table_db),
        ("jsonpath_table.jed", jsonpath_table_db),
        ("tall_tree.jed", tall_tree_db),
        ("max_sep_table.jed", max_sep_table_db),
    ];
    for (name, build) in cases {
        let image = build().to_image(golden_page_size_of(name), 1).unwrap();
        assert_eq!(image, fixture(name), "serialized bytes differ from {name}");
    }
}

#[test]
fn statistics_semantic_corruption_is_rejected() {
    let mut image = fixture("statistics_table.jed");
    // The fresh table's column-0 summary: its key carries its kind, table and column, and its body
    // leads with the flags byte (distribution alone), then the four i64 counts. The body is found
    // as this core encodes it. Forge a reserved flag while keeping the containing page's checksum
    // valid, so this reaches the statistics decoder.
    let loaded = jed::executor::Engine::from_image_in(&image, &golden_env()).unwrap();
    let body = jed::format::statistics_summary_body(loaded.committed(), "fresh", 0);
    assert_eq!(body[0], 2, "the summary's flags byte is distribution alone");
    let pattern = &body[..1 + 32];
    let matches: Vec<usize> = image
        .windows(pattern.len())
        .enumerate()
        .filter_map(|(at, bytes)| (bytes == pattern).then_some(at))
        .collect();
    assert_eq!(matches.len(), 1, "locate one statistics summary");
    let flags = matches[0];
    image[flags] = 0x80;
    let page_start = flags / GOLDEN_PAGE_SIZE as usize * GOLDEN_PAGE_SIZE as usize;
    refresh_test_page_crc(&mut image, page_start);
    let error = match Database::from_image(&image, golden_env()) {
        Ok(_) => panic!("reserved statistics flag must be rejected"),
        Err(error) => error,
    };
    assert_eq!(error.code(), "XX001");
}

/// READ side: loading a golden reproduces the same rows the builder produced. The
/// torn-meta goldens must read through the valid slot to the pk_table content.
#[test]
fn read_goldens_reproduces_rows() {
    let cases: &[(&str, Builder, &str)] = &[
        ("one_table_empty.jed", one_table_empty_db, "t"),
        ("row_count_table.jed", row_count_table_db, "t"),
        ("overflow_table.jed", overflow_table_db, "t"),
        ("compressed_table.jed", compressed_table_db, "t"),
        ("pk_table.jed", pk_table_db, "t"),
        ("text_table.jed", text_table_db, "t"),
        ("bool_table.jed", bool_table_db, "t"),
        ("bool_pk_table.jed", bool_pk_table_db, "t"),
        ("decimal_table.jed", decimal_table_db, "t"),
        ("decimal_fixed_table.jed", decimal_fixed_table_db, "t"),
        ("compact_leaf_table.jed", compact_leaf_table_db, "t"),
        ("compact_leaf_table.jed", compact_leaf_table_db, "u"),
        ("multiway_split.jed", multiway_split_db, "a"),
        ("multiway_split.jed", multiway_split_db, "b"),
        ("bytea_table.jed", bytea_table_db, "t"),
        ("text_pk_table.jed", text_pk_table_db, "t"),
        ("bytea_pk_table.jed", bytea_pk_table_db, "t"),
        ("decimal_pk_table.jed", decimal_pk_table_db, "t"),
        ("uuid_table.jed", uuid_table_db, "t"),
        ("default_table.jed", default_table_db, "t"),
        ("default_expr_table.jed", default_expr_table_db, "t"),
        ("timestamp_table.jed", timestamp_table_db, "t"),
        ("timestamptz_table.jed", timestamptz_table_db, "t"),
        ("interval_table.jed", interval_table_db, "t"),
        ("interval_pk_table.jed", interval_pk_table_db, "t"),
        ("float64_table.jed", float64_table_db, "t"),
        ("float32_table.jed", float32_table_db, "t"),
        ("float64_pk_table.jed", float64_pk_table_db, "fk"),
        ("float32_pk_table.jed", float32_pk_table_db, "fk"),
        ("date_table.jed", date_table_db, "t"),
        ("nopk_table.jed", nopk_table_db, "r"),
        ("composite_pk_table.jed", composite_pk_table_db, "t"),
        ("check_table.jed", check_table_db, "t"),
        ("index_table.jed", index_table_db, "t"),
        ("unique_table.jed", unique_table_db, "t"),
        ("expr_index_table.jed", expr_index_table_db, "t"),
        ("partial_index_table.jed", partial_index_table_db, "t"),
        ("timezone_index_table.jed", timezone_index_table_db, "t"),
        ("gin_array_table.jed", gin_array_table_db, "t"),
        ("gin_gap_table.jed", gin_gap_table_db, "t"),
        ("gin_uuid_table.jed", gin_uuid_table_db, "t"),
        ("gin_float_table.jed", gin_float_table_db, "t"),
        ("gin_interval_table.jed", gin_interval_table_db, "t"),
        ("gin_jsonb_table.jed", gin_jsonb_table_db, "t"),
        ("gin_multi_table.jed", gin_multi_table_db, "t"),
        ("gin_text_table.jed", gin_text_table_db, "t"),
        (
            "gin_decimal_bytea_table.jed",
            gin_decimal_bytea_table_db,
            "t",
        ),
        ("fk_table.jed", fk_table_db, "c"),
        ("composite_type_table.jed", composite_type_table_db, "t"),
        ("function_table.jed", function_table_db, "t"),
        ("operator_table.jed", operator_table_db, "t"),
        ("set_function_table.jed", set_function_table_db, "t"),
        ("window_function_table.jed", window_function_table_db, "t"),
        ("temporal_typmod_table.jed", temporal_typmod_table_db, "t"),
        ("temporal_typmod_table.jed", temporal_typmod_table_db, "u"),
        ("temporal_typmod_table.jed", temporal_typmod_table_db, "v"),
        ("composite_key_table.jed", composite_key_table_db, "t"),
        ("nested_composite_table.jed", nested_composite_table_db, "t"),
        ("array_table.jed", array_table_db, "t"),
        (
            "container_default_table.jed",
            container_default_table_db,
            "t",
        ),
        ("varbytes_length_table.jed", varbytes_length_table_db, "t"),
        ("varbytes_length_table.jed", varbytes_length_table_db, "u"),
        ("range_table.jed", range_table_db, "t"),
        ("range_pk_table.jed", range_pk_table_db, "t"),
        ("array_pk_table.jed", array_pk_table_db, "k"),
        ("gist_range_table.jed", gist_range_table_db, "t"),
        ("gist_scalar_table.jed", gist_scalar_table_db, "t"),
        ("gist_expression_table.jed", gist_expression_table_db, "t"),
        ("gist_exclude_table.jed", gist_exclude_table_db, "booking"),
        ("exclude_followon_table.jed", exclude_followon_table_db, "t"),
        ("gist_followon_table.jed", gist_followon_table_db, "t"),
        ("array_composite_table.jed", array_composite_table_db, "t"),
        (
            "composite_array_field_table.jed",
            composite_array_field_table_db,
            "t",
        ),
        (
            "composite_range_field_table.jed",
            composite_range_field_table_db,
            "t",
        ),
        ("collation_table.jed", collation_table_db, "t"),
        ("collation_pk_table.jed", collation_pk_table_db, "t"),
        ("collation_array_table.jed", collation_array_table_db, "t"),
        ("json_table.jed", json_table_db, "t"),
        ("jsonb_table.jed", jsonb_table_db, "t"),
        ("jsonpath_table.jed", jsonpath_table_db, "t"),
        ("serial_table.jed", serial_table_db, "t"),
        ("identity_table.jed", identity_table_db, "t"),
        ("view_table.jed", view_table_db, "t"),
        ("time_table.jed", time_table_db, "t"),
        ("time_table.jed", time_table_db, "v"),
        ("matview_table.jed", matview_table_db, "mv"),
        ("view_options_table.jed", view_options_table_db, "t"),
        ("tall_tree.jed", tall_tree_db, "t"),
        ("max_sep_table.jed", max_sep_table_db, "m"),
        ("torn_meta_slot0.jed", pk_table_db, "t"),
        ("torn_meta_slot1.jed", pk_table_db, "t"),
    ];
    for (name, build, table) in cases {
        let loaded = Database::from_image(&fixture(name), golden_env())
            .unwrap_or_else(|e| panic!("load {name}: {}", e.message()))
            .session(SessionOptions::default())
            .unwrap();
        let expected = build();
        assert_eq!(
            loaded.rows_in_key_order(table),
            expected.rows_in_key_order(table),
            "rows from {name} differ",
        );
    }

    // Empty database: zero tables, and a missing table reads as None.
    let empty = Database::from_image(&fixture("empty_db.jed"), golden_env())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    assert!(empty.table("t").is_none());
}

/// READ side, FK match type: the v40 match_full bit of the actions byte decodes exactly — only
/// `c_x_y_fkey` is MATCH FULL (a rows-only check cannot see it).
#[test]
fn read_golden_fk_match_full() {
    let loaded = Database::from_image(&fixture("fk_table.jed"), golden_env())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    let full: Vec<(String, bool)> = loaded
        .table("c")
        .expect("table c")
        .foreign_keys
        .iter()
        .map(|f| (f.name.clone(), f.match_full))
        .collect();
    assert_eq!(
        full,
        vec![
            ("c_code_fk".to_string(), false),
            ("c_mgr_fkey".to_string(), false),
            ("c_pid_fkey".to_string(), false),
            ("c_x_y_fkey".to_string(), true),
        ]
    );
}

/// READ side, catalog detail: column names, types, and flags survive exactly (a read
/// bug in an unexercised flag would otherwise slip past a rows-only check).
#[test]
fn read_golden_reconstructs_catalog() {
    let loaded = Database::from_image(&fixture("pk_table.jed"), golden_env())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    let t = loaded.table("t").expect("table t");
    assert_eq!(t.name, "t");
    assert_eq!(t.columns.len(), 2);

    assert_eq!(t.columns[0].name, "id");
    assert_eq!(t.columns[0].ty.scalar(), ScalarType::Int32);
    assert!(t.columns[0].primary_key);
    assert!(t.columns[0].not_null);

    assert_eq!(t.columns[1].name, "v");
    assert_eq!(t.columns[1].ty.scalar(), ScalarType::Int16);
    assert!(!t.columns[1].primary_key);
    assert!(!t.columns[1].not_null);

    // A NULL value round-trips (id 3's v).
    let rows = loaded.rows_in_key_order("t").unwrap();
    assert_eq!(rows[2], vec![Value::Int(3), Value::Null]);
}

/// A column DEFAULT survives serialize→load: after loading the golden, a fresh INSERT that
/// omits the defaulted columns applies the *persisted* defaults — proving the default value
/// (not just its byte length) round-trips through the catalog (constraints.md §2).
#[test]
fn default_survives_load() {
    let mut loaded = Database::from_image(&fixture("default_table.jed"), golden_env())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    run(&mut loaded, "INSERT INTO t (id) VALUES (3)");
    let rows = loaded.rows_in_key_order("t").unwrap();
    let last = rows.last().expect("a row");
    // id=3 (last in key order) takes every persisted default: n=0, note='none', maybe=NULL,
    // req=7, plain=NULL (and amt=1.50, not asserted here).
    assert_eq!(last[0], Value::Int(3));
    assert_eq!(last[1], Value::Int(0));
    assert_eq!(last[2], Value::Text("none".to_string()));
    assert_eq!(last[3], Value::Null);
    assert_eq!(last[4], Value::Int(7));
    assert_eq!(last[6], Value::Null);
}

/// An array or range column's expression DEFAULT survives serialize→load (format.md, v92): a fresh
/// INSERT that omits the columns applies the persisted defaults.
#[test]
fn container_default_survives_load() {
    let mut loaded = Database::from_image(&fixture("container_default_table.jed"), golden_env())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    run(&mut loaded, "INSERT INTO t (id) VALUES (3)");
    let rows = loaded.rows_in_key_order("t").unwrap();
    let last: Vec<String> = rows
        .last()
        .expect("a row")
        .iter()
        .map(Value::render)
        .collect();
    assert_eq!(last, ["3", "{}", "{1,2}", "[1,5)"]);
}

/// A no-PK table's monotonic rowid counter must be reconstructed on load, so inserts
/// after a load don't collide with persisted rowids (the step-6 mutation fix).
#[test]
fn rowid_counter_survives_serialize_and_load() {
    let db = nopk_table_db(); // existing rows take rowids 0, 1, 2 (built at GOLDEN_PAGE_SIZE)
    let image = db.to_image(GOLDEN_PAGE_SIZE, 1).unwrap();
    let mut loaded = Database::from_image(&image, golden_env())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    // The next insert must get rowid 3, not 0 — otherwise it collides (23505).
    loaded
        .query_outcome("INSERT INTO r VALUES (10, 100)", &[])
        .expect("insert after load");
    assert_eq!(loaded.rows_in_key_order("r").unwrap().len(), 4);
}

/// The default 8 KiB page size also round-trips (goldens stay at 256 for reviewable hex, but the
/// real default must work too). Built at 8192 so the in-memory tree is sized for it (the
/// page-backed B-tree's fan-out tracks the page size — spec/fileformat/format.md).
#[test]
fn round_trip_at_default_page_size() {
    let mut db = Database::create_memory(MemoryOptions {
        environment: golden_env(),
        page_size: 8192,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, v i16)");
    for i in 1..=20i64 {
        let v = if i == 3 {
            "NULL".to_string()
        } else {
            (i * 10).to_string()
        };
        run(&mut db, &format!("INSERT INTO t VALUES ({i}, {v})"));
    }
    let image = db.to_image(8192, 1).unwrap();
    let loaded = Database::from_image(&image, golden_env())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    assert_eq!(
        loaded.rows_in_key_order("t"),
        db.rows_in_key_order("t"),
        "8 KiB round trip preserves rows",
    );
    // Re-serializing the loaded database yields identical bytes (determinism).
    assert_eq!(loaded.to_image(8192, 1).unwrap(), image);
}

/// The `mood` enum-type entry body in `enum_table.jed` (format.md *Enum-type entry*):
/// `label_count u32 = 4`, then each label (`u8` length + UTF-8) with its sort key (`u8` length +
/// bytes), in sort-key order — sad 80, meh 80 80, ok 81, happy 82.
const MOOD_ENTRY: &[u8] =
    b"\x00\x00\x00\x04\x03sad\x01\x80\x03meh\x02\x80\x80\x02ok\x01\x81\x05happy\x01\x82";

/// `enum_table.jed` with `patch` applied to the bytes of its `mood` entry (offsets relative to
/// `MOOD_ENTRY`) and the page checksum refreshed.
fn patched_enum_image(patch: &[(usize, u8)]) -> Vec<u8> {
    let mut image = fixture("enum_table.jed");
    let at = image
        .windows(MOOD_ENTRY.len())
        .position(|bytes| bytes == MOOD_ENTRY)
        .expect("locate the mood enum entry");
    for &(offset, byte) in patch {
        image[at + offset] = byte;
    }
    let page_start = at / GOLDEN_PAGE_SIZE as usize * GOLDEN_PAGE_SIZE as usize;
    refresh_test_page_crc(&mut image, page_start);
    image
}

fn assert_enum_image_rejected(image: &[u8], what: &str) {
    match Database::from_image(image, golden_env()) {
        Ok(_) => panic!("{what} must be rejected"),
        Err(error) => assert_eq!(error.code(), "XX001", "{what}: {}", error.message()),
    }
}

/// A corrupt enum-type entry is `XX001` at load (format.md *Enum-type entry*): sort keys not
/// strictly ascending, a malformed sort key, a repeated label, and bytes after the last label.
#[test]
fn enum_entry_corruption_is_rejected() {
    // ok's key 81 → 7f: below meh's 80 80, so the keys are no longer ascending.
    assert_enum_image_rejected(
        &patched_enum_image(&[(21, 0x7f)]),
        "unordered enum sort keys",
    );
    // happy's key 82 → 01: a sort key never ends in 0x01 (enum.md §3).
    assert_enum_image_rejected(
        &patched_enum_image(&[(29, 0x01)]),
        "a malformed enum sort key",
    );
    // meh → sad: two equal labels.
    assert_enum_image_rejected(
        &patched_enum_image(&[(11, b's'), (12, b'a'), (13, b'd')]),
        "a repeated enum label",
    );
    // label_count 4 → 3: happy's bytes trail the last counted label.
    assert_enum_image_rejected(&patched_enum_image(&[(3, 3)]), "trailing enum entry bytes");
    // The unpatched fixture still loads, so each rejection is the patch's doing.
    assert!(Database::from_image(&patched_enum_image(&[]), golden_env()).is_ok());
}

/// `domain_table.jed` with the bytes `find` (located once) patched at `patch` offsets relative to
/// it, and the page checksum refreshed.
fn patched_domain_image(find: &[u8], patch: &[(usize, u8)]) -> Vec<u8> {
    let mut image = fixture("domain_table.jed");
    let at = image
        .windows(find.len())
        .position(|bytes| bytes == find)
        .expect("locate the patched bytes");
    for &(offset, byte) in patch {
        image[at + offset] = byte;
    }
    let page_start = at / GOLDEN_PAGE_SIZE as usize * GOLDEN_PAGE_SIZE as usize;
    refresh_test_page_crc(&mut image, page_start);
    image
}

/// The `posint` domain entry body (format.md *Domain entry*): base `i32` (a v74 type reference: code
/// 26, directory index 0, typmod −1), flags 0, one check `posint_check` (flags 0, text `value > 0`).
const POSINT_ENTRY: &[u8] =
    b"\x1a\x00\x00\xff\xff\xff\xff\x00\x00\x01\x00\x0cposint_check\x00\x00\x09value > 0";
/// The `small` domain entry body's head: base domain `posint` (code 22), flags (not_null, default).
const SMALL_ENTRY_HEAD: &[u8] = b"\x16\x00\x06posint\x03\x00\x0esmall_not_null";
/// Column `id`'s entry: code 22, flags (not_null), the domain name `small`.
const ID_COLUMN: &[u8] = b"\x02id\x16\x02\x00\x05small";

/// A corrupt domain entry, or a type code 22 that names no domain, is `XX001` at load (format.md
/// *Domain entry*).
#[test]
fn domain_entry_corruption_is_rejected() {
    let rejected = |image: Vec<u8>, what: &str| match Database::from_image(&image, golden_env()) {
        Ok(_) => panic!("{what} must be rejected"),
        Err(error) => assert_eq!(error.code(), "XX001", "{what}: {}", error.message()),
    };
    rejected(
        patched_domain_image(POSINT_ENTRY, &[(7, 0x08)]),
        "a reserved domain flag",
    );
    rejected(
        patched_domain_image(POSINT_ENTRY, &[(24, 0x02)]),
        "a reserved domain check flag",
    );
    rejected(
        patched_domain_image(POSINT_ENTRY, &[(0, 0x63)]),
        "an unknown domain base type code",
    );
    rejected(
        patched_domain_image(POSINT_ENTRY, &[(0, 0x02)]),
        "a retired domain base type code",
    );
    rejected(
        patched_domain_image(POSINT_ENTRY, &[(1, 0x7f)]),
        "a domain base reference past the directory",
    );
    rejected(
        patched_domain_image(POSINT_ENTRY, &[(3, 0), (4, 0), (5, 0), (6, 0x05)]),
        "a typmod on a type that takes none",
    );
    rejected(
        patched_domain_image(SMALL_ENTRY_HEAD, &[(8, b'x')]),
        "a domain base naming no domain",
    );
    rejected(
        patched_domain_image(ID_COLUMN, &[(7, b'x')]),
        "a column type code 22 naming no domain",
    );
    // The unpatched fixture still loads, so each rejection is the patch's doing.
    assert!(Database::from_image(&patched_domain_image(POSINT_ENTRY, &[]), golden_env()).is_ok());
}

/// A stored enum value whose sort key names no label of its type is `XX001` when it is read
/// (format.md *Value codec*, enum): happy's key moves from 82 to 83, a well-formed key no stored
/// value has, so the rows that stored 82 now name nothing.
#[test]
fn enum_value_with_unknown_sort_key_is_rejected() {
    let image = patched_enum_image(&[(29, 0x83)]);
    // The entry itself is valid, so the load succeeds; only reading a stored value fails.
    let mut db = Database::from_image(&image, golden_env())
        .unwrap_or_else(|e| panic!("a well-formed enum entry must load: {}", e.message()))
        .session(SessionOptions::default())
        .unwrap();
    let error = db
        .query_outcome("SELECT m, ms, note, d FROM t", &[])
        .expect_err("a stored enum value naming no label must be rejected");
    assert_eq!(error.code(), "XX001", "{}", error.message());
}

/// `bpchar_table.jed` with the bytes at `pattern` replaced by `replacement` and the page checksum
/// refreshed.
fn patched_bpchar_image(pattern: &[u8], replacement: &[u8]) -> Vec<u8> {
    assert_eq!(pattern.len(), replacement.len());
    let mut image = fixture("bpchar_table.jed");
    let at = image
        .windows(pattern.len())
        .position(|bytes| bytes == pattern)
        .expect("locate the patched bytes");
    image[at..at + pattern.len()].copy_from_slice(replacement);
    let page_start = at / GOLDEN_PAGE_SIZE as usize * GOLDEN_PAGE_SIZE as usize;
    refresh_test_page_crc(&mut image, page_start);
    image
}

/// A corrupt bpchar entry is `XX001` (format.md v60, v74): a column or composite field whose type
/// reference becomes the retired code 23 (bpchar's code before v74) or 25 (the retired host
/// descriptor) fails the load, and a stored bpchar value that is not UTF-8 fails the read, as a text
/// value does.
#[test]
fn bpchar_entry_corruption_is_rejected() {
    for (pattern, replacement, what) in [
        (
            &b"\x00\x01b\x1a"[..],
            &b"\x00\x01b\x19"[..],
            "a column type code 25",
        ),
        (
            &b"\x00\x01b\x1a"[..],
            &b"\x00\x01b\x17"[..],
            "a column type code 23",
        ),
        (
            &b"\x00\x01f\x1a"[..],
            &b"\x00\x01f\x19"[..],
            "a field type code 25",
        ),
    ] {
        match Database::from_image(&patched_bpchar_image(pattern, replacement), golden_env()) {
            Ok(_) => panic!("{what} must be rejected"),
            Err(error) => assert_eq!(error.code(), "XX001", "{what}: {}", error.message()),
        }
    }
    let mut db = Database::from_image(&patched_bpchar_image(b"free", b"\xffree"), golden_env())
        .unwrap_or_else(|e| panic!("the catalog is intact: {}", e.message()))
        .session(SessionOptions::default())
        .unwrap();
    let error = db
        .query_outcome("SELECT b FROM t", &[])
        .expect_err("a non-UTF-8 bpchar value must be rejected");
    assert_eq!(error.code(), "XX001", "{}", error.message());
    // The unpatched fixture loads and reads, so each rejection is the patch's doing.
    let mut db = Database::from_image(&fixture("bpchar_table.jed"), golden_env())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    assert!(db.query_outcome("SELECT b FROM t", &[]).is_ok());
}

/// A corrupt time entry is `XX001` (format.md v66, v74): column `a`'s reference code 26 becomes the
/// retired 24 (time's code before v74), or its typmod 3 becomes 7, and fails the load; the unpatched
/// fixture (the same pattern written back unchanged) loads.
#[test]
fn time_entry_corruption_is_rejected() {
    // column `a time(3)`: name, code 26, flags 0, directory index 0, typmod 3.
    let a: &[u8] = b"\x00\x01a\x1a\x00\x00\x01\x00\x00\x00\x03";
    for (pattern, replacement, what) in [
        (
            a,
            &b"\x00\x01a\x18\x00\x00\x01\x00\x00\x00\x03"[..],
            "a column type code 24",
        ),
        (
            a,
            &b"\x00\x01a\x1a\x00\x00\x01\x00\x00\x00\x07"[..],
            "a time precision above 6",
        ),
        (a, a, "the unpatched fixture"),
    ] {
        let mut image = fixture("time_table.jed");
        let at = image
            .windows(pattern.len())
            .position(|bytes| bytes == pattern)
            .expect("locate the column entry");
        image[at..at + pattern.len()].copy_from_slice(replacement);
        let page_start = at / GOLDEN_PAGE_SIZE as usize * GOLDEN_PAGE_SIZE as usize;
        refresh_test_page_crc(&mut image, page_start);
        let loaded = Database::from_image(&image, golden_env());
        if pattern == replacement {
            assert!(loaded.is_ok(), "{what} loads");
        } else {
            match loaded {
                Ok(_) => panic!("{what} must be rejected"),
                Err(error) => assert_eq!(error.code(), "XX001", "{what}: {}", error.message()),
            }
        }
    }
}

/// A partial GiST index that no exclusion names is legal from v65 (gist.md §5.1), but a partial
/// index of any other non-btree kind stays `XX001`: `gist_followon_table.jed`'s partial `t_span_live`
/// with its index kind patched from GiST (2) to GIN (1) fails the load. The unpatched fixture loads
/// and serves the partial read.
#[test]
fn gist_followon_entry_corruption_is_rejected() {
    // name `t_span_live`, one key (column 2), flags bit1 has_predicate, kind 2 (GiST). From v74 the
    // golden's table entry is long enough to be stored compressed, so the patch goes into the same
    // catalog written at a page size that keeps it inline.
    const PS: usize = 4096;
    let pattern = b"t_span_live\x00\x01\x00\x02\x02\x02";
    let replacement = b"t_span_live\x00\x01\x00\x02\x02\x01";
    let mut image = gist_followon_table_db().to_image(PS as u32, 1).unwrap();
    let at = image
        .windows(pattern.len())
        .position(|bytes| bytes == pattern)
        .expect("locate the index entry");
    image[at..at + pattern.len()].copy_from_slice(replacement);
    refresh_page_crc_at(&mut image, at / PS * PS, PS);
    match Database::from_image(&image, golden_env()) {
        Ok(_) => panic!("a partial GIN index must be rejected"),
        Err(error) => assert_eq!(error.code(), "XX001", "{}", error.message()),
    }
    let mut db = Database::from_image(&fixture("gist_followon_table.jed"), golden_env())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    let rows = query_rows(
        &mut db,
        "SELECT id FROM t WHERE live AND span && int4range(2,6) ORDER BY id",
    );
    assert_eq!(rows.len(), 1);
    assert_eq!(format!("{:?}", rows[0][0]), format!("{:?}", Value::Int(1)));
}

/// `array_typmod_table.jed` with the bytes at `pattern` (a unique run inside a catalog entry)
/// replaced by `replacement` and the page checksum refreshed.
fn patched_array_typmod_image(pattern: &[u8], replacement: &[u8]) -> Vec<u8> {
    assert_eq!(pattern.len(), replacement.len());
    let mut image = fixture("array_typmod_table.jed");
    let at = image
        .windows(pattern.len())
        .position(|bytes| bytes == pattern)
        .expect("locate the element descriptor");
    image[at..at + pattern.len()].copy_from_slice(replacement);
    let page_start = at / GOLDEN_PAGE_SIZE as usize * GOLDEN_PAGE_SIZE as usize;
    refresh_test_page_crc(&mut image, page_start);
    image
}

/// An array element reference whose typmod is not one its preloaded type packs is `XX001` at load
/// (format.md v59, v74 *Type reference*): a decimal precision above 1000 or an `i16` scale outside
/// ±1000 (v61), a timestamp precision above 6, an unknown interval qualifier, a precision on a
/// qualifier without SECOND, a typmod below −1 — on a column, and on a composite's array field — and
/// the retired scalar element codes.
#[test]
fn array_element_typmod_corruption_is_rejected() {
    // Column `n decimal(5,2)[]`: name, code 15, flags, element reference code 26, index 0, typmod
    // 5<<16|2.
    let n: &[u8] = b"\x00\x01n\x0f\x00\x1a\x00\x00\x00\x05\x00\x02";
    // Column `ts timestamp(2)[]`: element reference index 4, typmod 2.
    let ts: &[u8] = b"\x00\x02ts\x0f\x00\x1a\x00\x04\x00\x00\x00\x02";
    // Column `iv interval day to second(1)[]`: element reference index 2, typmod 10<<16|1.
    let iv: &[u8] = b"\x00\x02iv\x0f\x00\x1a\x00\x02\x00\x0a\x00\x01";
    let cases: [(&[u8], &[u8], &str); 9] = [
        (
            n,
            b"\x00\x01n\x0f\x00\x1a\x00\x00\x03\xe9\x00\x02",
            "a decimal element precision above 1000",
        ),
        (
            n,
            b"\x00\x01n\x0f\x00\x1a\x00\x00\x00\x05\x03\xe9",
            "a decimal element scale above 1000",
        ),
        (
            n,
            b"\x00\x01n\x0f\x00\x1a\x00\x00\x00\x05\xfc\x17",
            "a decimal element scale below -1000",
        ),
        (
            n,
            b"\x00\x01n\x0f\x00\x1a\x00\x00\xff\xff\xff\xfe",
            "a typmod below -1",
        ),
        (
            n,
            b"\x00\x01n\x0f\x00\x06\x00\x00\x00\x05\x00\x02",
            "a retired element type code 6",
        ),
        (
            ts,
            b"\x00\x02ts\x0f\x00\x1a\x00\x04\x00\x00\x00\x07",
            "a timestamp element precision above 6",
        ),
        (
            iv,
            b"\x00\x02iv\x0f\x00\x1a\x00\x02\x00\x0e\x00\x01",
            "an unknown interval element qualifier",
        ),
        (
            iv,
            b"\x00\x02iv\x0f\x00\x1a\x00\x02\x00\x01\x00\x01",
            "an interval element precision without SECOND",
        ),
        // Composite field `xs decimal(4,1)[]`: code 15, element reference index 0, typmod
        // 4<<16|1, flags.
        (
            b"\x00\x02xs\x0f\x1a\x00\x00\x00\x04\x00\x01\x00",
            b"\x00\x02xs\x0f\x1a\x00\x00\x00\x04\xfc\x17\x00",
            "a composite array field's element scale below -1000",
        ),
    ];
    for (pattern, replacement, what) in cases {
        match Database::from_image(
            &patched_array_typmod_image(pattern, replacement),
            golden_env(),
        ) {
            Ok(_) => panic!("{what} must be rejected"),
            Err(error) => assert_eq!(error.code(), "XX001", "{what}: {}", error.message()),
        }
    }
    // The unpatched fixture loads, so each rejection is the patch's doing.
    assert!(Database::from_image(&patched_array_typmod_image(n, n), golden_env()).is_ok());
}

/// host_inet_table.jed's page size: its IPv6 values make rows wider than a 256-byte page admits.
const HOST_INET_GOLDEN_PAGE_SIZE: u32 = 1024;

/// The statements that build host_inet_table.jed. Must match spec/fileformat/verify.rb's
/// HOST_INET_TABLE.
const HOST_INET_GOLDEN_SQL: &[&str] = &[
    "CREATE TYPE endpoint AS (addr inet, port i32)",
    "CREATE DOMAIN subnet AS cidr",
    "CREATE TABLE t (id i32 PRIMARY KEY, a inet NOT NULL, n subnet, tags inet[], e endpoint)",
    "INSERT INTO t VALUES (1, '192.168.1.5/24', '192.168.1.0/24', '{10.0.0.1,::1}', ROW('10.1.2.3', 80)), \
     (2, '10.1.2.3', '10.0.0.0/8', NULL, NULL), \
     (3, '::1', '::/0', '{}', ROW('2001:db8::1', 443)), \
     (4, '2001:db8::5/64', NULL, '{NULL}', NULL), \
     (5, '10.9.8.7/16', '10.9.0.0/16', NULL, NULL), \
     (6, '172.16.0.1/12', '172.16.0.0/12', NULL, NULL)",
    "CREATE INDEX t_a ON t USING gist (a inet_ops)",
    "CREATE INDEX t_masklen ON t (masklen(a))",
    "CREATE TABLE k (n cidr PRIMARY KEY)",
    "INSERT INTO k VALUES ('10.0.0.0/8'), ('10.1.0.0/16'), ('::/0')",
];

/// An environment with the inet example extension registered.
fn inet_env() -> jed::Environment {
    jed::hostext::inet::register(jed::Environment::builder())
        .expect("register inet")
        .build()
}

/// host_inet_table.jed (format v67, spec/design/host-types.md §8), built with the inet example
/// extension: inet/cidr columns, a domain over cidr, an inet[] column, a composite with an inet
/// field, a GiST index over inet (six rows, so a split and an interior union), an expression index
/// whose host function takes inet (a host-typed dependency), and a cidr PRIMARY KEY. Mirrors
/// impl/go/host_inet_golden_test.go.
fn host_inet_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: inet_env(),
        page_size: HOST_INET_GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    for sql in HOST_INET_GOLDEN_SQL {
        run(&mut db, sql);
    }
    db
}

/// The Rust core writes host_inet_table.jed byte-identically.
#[test]
fn host_inet_golden_write() {
    let image = host_inet_table_db()
        .to_image(HOST_INET_GOLDEN_PAGE_SIZE, 1)
        .unwrap();
    let want = fixture("host_inet_table.jed");
    assert!(
        image == want,
        "host_inet_table.jed: Rust's image differs from the golden ({} vs {} bytes)",
        image.len(),
        want.len()
    );
}

/// The golden opens with the extension, reads back its rows through both indexes, and checks clean
/// at every level (its GiST and expression indexes included, nothing skipped).
#[test]
fn host_inet_golden_read() {
    let path = PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("host_inet_golden_{}.jed", std::process::id()));
    let _ = std::fs::remove_file(&path);
    std::fs::write(&path, fixture("host_inet_table.jed")).unwrap();
    let db = Database::open_with_options(
        &path,
        jed::OpenOptions {
            environment: inet_env(),
            ..Default::default()
        },
    )
    .unwrap_or_else(|e| panic!("open: {}", e.message()));
    let mut s = db.session(SessionOptions::default()).unwrap();
    for (sql, want) in [
        (
            "SELECT id, a, n, tags, e FROM t ORDER BY id",
            "1|192.168.1.5/24|192.168.1.0/24|{10.0.0.1,::1}|(10.1.2.3,80); 2|10.1.2.3|10.0.0.0/8|NULL|NULL; 3|::1|::/0|{}|(2001:db8::1,443); 4|2001:db8::5/64|NULL|{NULL}|NULL; 5|10.9.8.7/16|10.9.0.0/16|NULL|NULL; 6|172.16.0.1/12|172.16.0.0/12|NULL|NULL",
        ),
        (
            "SELECT id FROM t WHERE a << '10.0.0.0/8' ORDER BY id",
            "2; 5",
        ),
        ("SELECT id FROM t WHERE masklen(a) = 128 ORDER BY id", "3"),
        (
            "SELECT n FROM k ORDER BY n",
            "10.0.0.0/8; 10.1.0.0/16; ::/0",
        ),
    ] {
        let rows = match s
            .query_outcome(sql, &[])
            .unwrap_or_else(|e| panic!("{sql}: {}", e.message()))
        {
            jed::Outcome::Query { rows, .. } => rows,
            jed::Outcome::Statement { .. } => panic!("{sql}: expected rows"),
        };
        let got = rows
            .iter()
            .map(|row| {
                row.iter()
                    .map(|v| match v {
                        Value::Null => "NULL".to_string(),
                        v => v.render(),
                    })
                    .collect::<Vec<_>>()
                    .join("|")
            })
            .collect::<Vec<_>>()
            .join("; ");
        assert_eq!(got, want, "{sql}");
    }
    for level in [jed::IntegrityLevel::Quick, jed::IntegrityLevel::Full] {
        let report = db
            .integrity_check(
                "main",
                &jed::IntegrityCheckOptions {
                    level,
                    max_findings: crate::Limit::Unlimited,
                    constraints: level == jed::IntegrityLevel::Full,
                    cancel: None,
                },
            )
            .unwrap();
        assert!(
            report.ok() && report.skipped.is_empty(),
            "{level:?}: {:#?} skipped {:#?}",
            report.findings,
            report.skipped
        );
    }
    drop(s);
    drop(db);
    let _ = std::fs::remove_file(&path);
}

/// The statements that build host_exclude_table.jed (format v87, spec/design/builtin-registration.md
/// §7 step 7d): an EXCLUDE over inet with inet_ops' `&&`, whose element persists the host operator
/// and whose backing GiST index records its function. Must match spec/fileformat/verify.rb's
/// HOST_EXCLUDE_TABLE. Mirrors impl/go/host_exclude_golden_test.go; the page size is
/// host_inet_table.jed's.
const HOST_EXCLUDE_GOLDEN_SQL: &[&str] = &[
    "CREATE TABLE t (id i32 PRIMARY KEY, net inet, EXCLUDE USING gist (net inet_ops WITH &&))",
    "INSERT INTO t VALUES (1, '10.0.0.0/16'), (2, '192.168.1.0/24'), (3, '2001:db8::/48'), \
     (4, NULL), (5, '10.1.0.0/16'), (6, '172.16.0.0/12'), (7, '::1')",
];

/// The Rust core writes host_exclude_table.jed byte-identically.
#[test]
fn host_exclude_golden_write() {
    let mut db = Database::create_memory(MemoryOptions {
        environment: inet_env(),
        page_size: HOST_INET_GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    for sql in HOST_EXCLUDE_GOLDEN_SQL {
        run(&mut db, sql);
    }
    let image = db.to_image(HOST_INET_GOLDEN_PAGE_SIZE, 1).unwrap();
    let want = fixture("host_exclude_table.jed");
    assert!(
        image == want,
        "host_exclude_table.jed: Rust's image differs from the golden ({} vs {} bytes)",
        image.len(),
        want.len()
    );
}

/// The golden opens with the extension, enforces its constraint, and checks clean.
#[test]
fn host_exclude_golden_read() {
    let path = PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("host_exclude_golden_{}.jed", std::process::id()));
    let _ = std::fs::remove_file(&path);
    std::fs::write(&path, fixture("host_exclude_table.jed")).unwrap();
    let db = Database::open_with_options(
        &path,
        jed::OpenOptions {
            environment: inet_env(),
            ..Default::default()
        },
    )
    .unwrap_or_else(|e| panic!("open: {}", e.message()));
    let mut s = db.session(SessionOptions::default()).unwrap();
    match s.query_outcome("INSERT INTO t VALUES (8, '10.0.3.0/24')", &[]) {
        Ok(_) => panic!("overlapping insert: Ok, want 23P01"),
        Err(e) => assert_eq!(e.code(), "23P01", "overlapping insert: {}", e.message()),
    }
    run(&mut s, "INSERT INTO t VALUES (8, '10.2.0.0/16')");
    for level in [jed::IntegrityLevel::Quick, jed::IntegrityLevel::Full] {
        let report = db
            .integrity_check(
                "main",
                &jed::IntegrityCheckOptions {
                    level,
                    max_findings: crate::Limit::Unlimited,
                    constraints: level == jed::IntegrityLevel::Full,
                    cancel: None,
                },
            )
            .unwrap();
        assert!(
            report.ok() && report.skipped.is_empty(),
            "{level:?}: {:#?} skipped {:#?}",
            report.findings,
            report.skipped
        );
    }
    drop(s);
    drop(db);
    let _ = std::fs::remove_file(&path);
}

/// The statements that build host_gin_table.jed (format v88, spec/design/builtin-registration.md
/// §7 step 7e): a GIN index over the layouts extension's wordset through its own wordset_ops, which
/// the index records. Must match spec/fileformat/verify.rb's HOST_GIN_TABLE. Its page size is
/// host_inet_table.jed's.
const HOST_GIN_GOLDEN_SQL: &[&str] = &[
    "CREATE TABLE t (id i32 PRIMARY KEY, s wordset)",
    "INSERT INTO t VALUES (1, 'red,green'), (2, 'blue'), (3, 'red,blue,red'), (4, ''), (5, NULL), \
     (6, 'green,,yellow')",
    "CREATE INDEX t_s ON t USING gin (s)",
];

/// The Rust core writes host_gin_table.jed byte-identically.
#[test]
fn host_gin_golden_write() {
    let mut db = Database::create_memory(MemoryOptions {
        environment: layouts_env(),
        page_size: HOST_INET_GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    for sql in HOST_GIN_GOLDEN_SQL {
        run(&mut db, sql);
    }
    let image = db.to_image(HOST_INET_GOLDEN_PAGE_SIZE, 1).unwrap();
    let want = fixture("host_gin_table.jed");
    assert!(
        image == want,
        "host_gin_table.jed: Rust's image differs from the golden ({} vs {} bytes)",
        image.len(),
        want.len()
    );
}

/// The golden opens with the extension, reads through its index, and checks clean.
#[test]
fn host_gin_golden_read() {
    let path = PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("host_gin_golden_{}.jed", std::process::id()));
    let _ = std::fs::remove_file(&path);
    std::fs::write(&path, fixture("host_gin_table.jed")).unwrap();
    let db = Database::open_with_options(
        &path,
        jed::OpenOptions {
            environment: layouts_env(),
            ..Default::default()
        },
    )
    .unwrap_or_else(|e| panic!("open: {}", e.message()));
    let mut s = db.session(SessionOptions::default()).unwrap();
    let ids: Vec<Value> = s
        .query("SELECT id FROM t WHERE s && 'yellow,blue' ORDER BY id", &[])
        .unwrap()
        .map(|r| r.unwrap().into_iter().next().unwrap())
        .collect();
    assert_eq!(ids, [Value::Int(2), Value::Int(3), Value::Int(6)]);
    for level in [jed::IntegrityLevel::Quick, jed::IntegrityLevel::Full] {
        let report = db
            .integrity_check(
                "main",
                &jed::IntegrityCheckOptions {
                    level,
                    max_findings: crate::Limit::Unlimited,
                    constraints: level == jed::IntegrityLevel::Full,
                    cancel: None,
                },
            )
            .unwrap();
        assert!(
            report.ok() && report.skipped.is_empty(),
            "{level:?}: {:#?} skipped {:#?}",
            report.findings,
            report.skipped
        );
    }
    drop(s);
    drop(db);
    let _ = std::fs::remove_file(&path);
}

/// host_layouts_table.jed's page size.
const HOST_LAYOUTS_GOLDEN_PAGE_SIZE: u32 = 1024;

/// The statements that build host_layouts_table.jed. Must match spec/fileformat/verify.rb's
/// HOST_LAYOUTS_TABLE.
const HOST_LAYOUTS_GOLDEN_SQL: &[&str] = &[
    "CREATE TYPE pair AS (x ord32, y hex3)",
    "CREATE DOMAIN pos AS ord32",
    "CREATE TABLE t (id ord64 PRIMARY KEY, a ord16, b ord32, c hex3, d hex8, e hex16, xs ord64[], ys hex3[], p pair, g pos)",
    "INSERT INTO t VALUES \
     ('#1', '#10', '#100', '000001', '0000000000000001', '00000000000000000000000000000001', '{#1,#2}', '{010203}', ROW('#7', 'aabbcc'), '#3'), \
     ('#2', '#20', '#200', '000002', '0000000000000002', '00000000000000000000000000000002', NULL, NULL, NULL, NULL), \
     ('#3', '#30', '#300', '000003', '0000000000000003', '00000000000000000000000000000003', '{}', '{}', NULL, '#-1'), \
     ('#-4', NULL, NULL, NULL, NULL, NULL, '{NULL}', '{NULL,ffffff}', ROW(NULL, NULL), NULL), \
     ('#5', '#-50', '#-500', 'ffffff', 'ffffffffffffffff', 'ffffffffffffffffffffffffffffffff', '{#5,#-6}', '{aabbcc,ddeeff}', ROW('#-1', '000000'), '#50'), \
     ('#6', '#32767', '#2147483647', '800000', '8000000000000000', '80000000000000000000000000000000', '{#9223372036854775807}', '{800000}', NULL, '#-2147483648'), \
     ('#7', '#-32768', '#-2147483648', '7fffff', '7fffffffffffffff', '7fffffffffffffffffffffffffffffff', '{#-9223372036854775808}', NULL, NULL, '#0'), \
     ('#8', '#0', '#0', '000000', '0000000000000000', '00000000000000000000000000000000', '{#0,#0,#0}', '{000000}', ROW('#0', '000001'), '#1')",
    "CREATE UNIQUE INDEX t_c ON t (c)",
    "CREATE INDEX t_d ON t (d)",
    "CREATE INDEX t_e ON t USING gist (e)",
    "CREATE TABLE k (k hex3 PRIMARY KEY, v ord16 DEFAULT '#9', w hex8 DEFAULT NULL, x hex3 DEFAULT 'abcdef')",
    "INSERT INTO k (k, v) VALUES ('0a0000', '#1'), ('000a00', '#2'), ('00000a', '#3')",
    "CREATE TABLE s (id i32 PRIMARY KEY, v icase, w opaque)",
    "INSERT INTO s VALUES (1, 'Bb', 'x'), (2, 'a', NULL), (3, 'C', 'Y'), (4, NULL, 'z')",
    "CREATE UNIQUE INDEX s_v ON s (v)",
    "CREATE TABLE m (id i32 PRIMARY KEY, b bounded(3), s step64(10), bs bounded(2)[])",
    "INSERT INTO m VALUES (1, 'abc', '#17', '{ab,c}'), (2, NULL, '#-25', NULL), (3, 'x', NULL, '{NULL,xy}')",
];

/// An environment with the layouts example extension registered.
fn layouts_env() -> jed::Environment {
    jed::hostext::layouts::register(jed::Environment::builder())
        .expect("register layouts")
        .build()
}

/// host_layouts_table.jed (format v71, spec/design/host-types.md §8), built with the layouts example
/// extension: integer- and bytes(n)-class host columns, keys, arrays, a composite field, a domain,
/// B-tree and GiST indexes, a bytes(3) primary key, a custom-key (icase) index beside a
/// non-comparable (opaque) column, and columns with typmods (bounded(3), step64(10),
/// bounded(2)[]). Mirrors impl/go/host_layouts_golden_test.go.
fn host_layouts_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: layouts_env(),
        page_size: HOST_LAYOUTS_GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    for sql in HOST_LAYOUTS_GOLDEN_SQL {
        run(&mut db, sql);
    }
    db
}

/// The statements that build host_bool_table.jed. Must match spec/fileformat/verify.rb's
/// HOST_BOOL_TABLE.
const HOST_BOOL_GOLDEN_SQL: &[&str] = &[
    "CREATE TYPE fpair AS (a flag, b i32)",
    "CREATE TABLE t (k flag, id i32, v flag, xs flag[], p fpair, PRIMARY KEY (k, id))",
    "INSERT INTO t VALUES ('no', 1, 'yes', '{yes,no}', ROW('yes', 7)), ('no', 2, NULL, NULL, NULL), \
     ('yes', 1, 'no', '{NULL}', ROW(NULL, NULL)), ('yes', 3, 'yes', '{}', ROW('no', -1))",
    "CREATE INDEX t_v ON t (v)",
    "CREATE INDEX t_vg ON t USING gist (v)",
    "CREATE TABLE d (id i32 PRIMARY KEY, f flag DEFAULT 'yes', g flag DEFAULT NULL)",
    "INSERT INTO d (id) VALUES (1), (2)",
];

/// host_bool_table.jed (format v71, spec/design/host-types.md §2.1, §8), built with the layouts
/// example extension's flag, a host type of the bool class: a leading primary-key member (elided
/// from the leaf), a value column with a B-tree and a GiST index (the scalar `=` opclass), an array,
/// a composite field, and constant defaults. Mirrors impl/go/host_bool_golden_test.go.
fn host_bool_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: layouts_env(),
        page_size: HOST_LAYOUTS_GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    for sql in HOST_BOOL_GOLDEN_SQL {
        run(&mut db, sql);
    }
    db
}

/// The Rust core writes host_bool_table.jed byte-identically.
#[test]
fn host_bool_golden_write() {
    let image = host_bool_table_db()
        .to_image(HOST_LAYOUTS_GOLDEN_PAGE_SIZE, 1)
        .unwrap();
    let want = fixture("host_bool_table.jed");
    assert!(
        image == want,
        "host_bool_table.jed: Rust's image differs from the golden ({} vs {} bytes)",
        image.len(),
        want.len()
    );
}

/// The golden opens with the extension, reads back its rows through its keys and indexes, and checks
/// clean at every level; without the extension the file opens but a column of an unregistered type
/// is XX002.
#[test]
fn host_bool_golden_read() {
    let path = PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("host_bool_golden_{}.jed", std::process::id()));
    let _ = std::fs::remove_file(&path);
    std::fs::write(&path, fixture("host_bool_table.jed")).unwrap();
    let db = Database::open_with_options(
        &path,
        jed::OpenOptions {
            environment: layouts_env(),
            ..Default::default()
        },
    )
    .unwrap_or_else(|e| panic!("open: {}", e.message()));
    let mut s = db.session(SessionOptions::default()).unwrap();
    for (sql, want) in [
        (
            "SELECT k, id, v, xs, p FROM t ORDER BY k, id",
            "no|1|yes|{yes,no}|(yes,7); no|2|NULL|NULL|NULL; yes|1|no|{NULL}|(,); yes|3|yes|{}|(no,-1)",
        ),
        ("SELECT id FROM t WHERE k = 'yes' ORDER BY id", "1; 3"),
        (
            "SELECT k, id FROM t WHERE v = 'yes' ORDER BY k, id",
            "no|1; yes|3",
        ),
        ("SELECT count(*) FROM t WHERE v = 'no'", "1"),
        (
            "SELECT id, f, g FROM d ORDER BY id",
            "1|yes|NULL; 2|yes|NULL",
        ),
    ] {
        let rows = match s
            .query_outcome(sql, &[])
            .unwrap_or_else(|e| panic!("{sql}: {}", e.message()))
        {
            jed::Outcome::Query { rows, .. } => rows,
            jed::Outcome::Statement { .. } => panic!("{sql}: expected rows"),
        };
        let got = rows
            .iter()
            .map(|row| {
                row.iter()
                    .map(|v| match v {
                        Value::Null => "NULL".to_string(),
                        v => v.render(),
                    })
                    .collect::<Vec<_>>()
                    .join("|")
            })
            .collect::<Vec<_>>()
            .join("; ");
        assert_eq!(got, want, "{sql}");
    }
    for level in [jed::IntegrityLevel::Quick, jed::IntegrityLevel::Full] {
        let report = db
            .integrity_check(
                "main",
                &jed::IntegrityCheckOptions {
                    level,
                    max_findings: crate::Limit::Unlimited,
                    constraints: level == jed::IntegrityLevel::Full,
                    cancel: None,
                },
            )
            .unwrap();
        assert!(
            report.ok() && report.skipped.is_empty(),
            "{level:?}: {:#?} skipped {:#?}",
            report.findings,
            report.skipped
        );
    }
    drop(s);
    drop(db);

    // Without the extension the database opens; a column of an unregistered type is XX002.
    let db = Database::open_with_options(&path, jed::OpenOptions::default())
        .unwrap_or_else(|e| panic!("open without the extension: {}", e.message()));
    let mut s = db.session(SessionOptions::default()).unwrap();
    match s.query_outcome("SELECT k FROM t", &[]) {
        Ok(_) => panic!("SELECT over an unregistered host type succeeded, want XX002"),
        Err(e) => assert_eq!(e.code(), "XX002", "{}", e.message()),
    }
    drop(s);
    drop(db);
    let _ = std::fs::remove_file(&path);
}

/// The statements that build host_class_rule_table.jed. Must match spec/fileformat/verify.rb's
/// HOST_CLASS_RULE_TABLE.
const HOST_CLASS_RULE_GOLDEN_SQL: &[&str] = &[
    "CREATE TYPE tpair AS (a tag(2), b scaled(4))",
    "CREATE DOMAIN tdom AS scaled(9)",
    "CREATE TABLE t (k tag(3), s scaled(4), w scaled(9), v scaled(12), u tag, d tdom, xs tag(2)[], \
     ys scaled(4)[], p tpair, PRIMARY KEY (k, s))",
    "INSERT INTO t VALUES ('ab', '#1', '#100000', '#123456789012', 'free', '#-7', '{a,bc}', '{#1,#-9999}', \
     ROW('x', '#12')), ('ab', '#-2', NULL, NULL, NULL, NULL, NULL, NULL, NULL), \
     ('zzz', '#9999', '#-999999999', '#-1', '', '#0', '{NULL}', '{}', ROW(NULL, NULL))",
    "CREATE INDEX t_u ON t (u)",
    "CREATE INDEX t_w ON t (w)",
    "CREATE TABLE d (id i32 PRIMARY KEY, t tag(3) DEFAULT 'x', s scaled(4) DEFAULT NULL, n scaled DEFAULT '#5')",
    "INSERT INTO d (id) VALUES (1), (2)",
];

/// host_class_rule_table.jed (format v73, spec/design/host-types.md §2.5, §8; layout-classes.md
/// §13.7 7i), built with the layouts example extension's tag(n) and scaled(p), whose class rules
/// make each use with a typmod store in its own class: primary-key members of bytes(3) and int16, an
/// int32 column with a B-tree, the registered int64 and varbytes uses, a domain base, array elements,
/// composite fields, and defaults. Mirrors impl/go/host_class_rule_golden_test.go.
fn host_class_rule_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: layouts_env(),
        page_size: HOST_LAYOUTS_GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    for sql in HOST_CLASS_RULE_GOLDEN_SQL {
        run(&mut db, sql);
    }
    db
}

/// The Rust core writes host_class_rule_table.jed byte-identically.
#[test]
fn host_class_rule_golden_write() {
    let image = host_class_rule_table_db()
        .to_image(HOST_LAYOUTS_GOLDEN_PAGE_SIZE, 1)
        .unwrap();
    let want = fixture("host_class_rule_table.jed");
    assert!(
        image == want,
        "host_class_rule_table.jed: Rust's image differs from the golden ({} vs {} bytes)",
        image.len(),
        want.len()
    );
}

/// The golden opens with the extension, reads back its rows through its keys and indexes, and checks
/// clean at every level; without the extension the file opens but a column of an unregistered type
/// is XX002.
#[test]
fn host_class_rule_golden_read() {
    let path = PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("host_class_rule_golden_{}.jed", std::process::id()));
    let _ = std::fs::remove_file(&path);
    std::fs::write(&path, fixture("host_class_rule_table.jed")).unwrap();
    let db = Database::open_with_options(
        &path,
        jed::OpenOptions {
            environment: layouts_env(),
            ..Default::default()
        },
    )
    .unwrap_or_else(|e| panic!("open: {}", e.message()));
    let mut s = db.session(SessionOptions::default()).unwrap();
    for (sql, want) in [
        (
            "SELECT k, s, w, v, u, d, xs, ys, p FROM t ORDER BY k, s",
            "ab |#-2|NULL|NULL|NULL|NULL|NULL|NULL|NULL; ab |#1|#100000|#123456789012|free|#-7|{\"a \",bc}|{#1,#-9999}|(\"x \",#12); zzz|#9999|#-999999999|#-1||#0|{NULL}|{}|(,)",
        ),
        ("SELECT s FROM t WHERE k = 'ab ' ORDER BY s", "#-2; #1"),
        ("SELECT k FROM t WHERE w = '#-999999999'", "zzz"),
        ("SELECT count(*) FROM t WHERE w = '#100000000000'", "0"),
        ("SELECT k FROM t WHERE u = 'free'", "ab "),
        (
            "SELECT id, t, s, n FROM d ORDER BY id",
            "1|x  |NULL|#5; 2|x  |NULL|#5",
        ),
    ] {
        let rows = match s
            .query_outcome(sql, &[])
            .unwrap_or_else(|e| panic!("{sql}: {}", e.message()))
        {
            jed::Outcome::Query { rows, .. } => rows,
            jed::Outcome::Statement { .. } => panic!("{sql}: expected rows"),
        };
        let got = rows
            .iter()
            .map(|row| {
                row.iter()
                    .map(|v| match v {
                        Value::Null => "NULL".to_string(),
                        v => v.render(),
                    })
                    .collect::<Vec<_>>()
                    .join("|")
            })
            .collect::<Vec<_>>()
            .join("; ");
        assert_eq!(got, want, "{sql}");
    }
    for level in [jed::IntegrityLevel::Quick, jed::IntegrityLevel::Full] {
        let report = db
            .integrity_check(
                "main",
                &jed::IntegrityCheckOptions {
                    level,
                    max_findings: crate::Limit::Unlimited,
                    constraints: level == jed::IntegrityLevel::Full,
                    cancel: None,
                },
            )
            .unwrap();
        assert!(
            report.ok() && report.skipped.is_empty(),
            "{level:?}: {:#?} skipped {:#?}",
            report.findings,
            report.skipped
        );
    }
    drop(s);
    drop(db);

    // Without the extension the database opens; a column of an unregistered type is XX002.
    let db = Database::open_with_options(&path, jed::OpenOptions::default())
        .unwrap_or_else(|e| panic!("open without the extension: {}", e.message()));
    let mut s = db.session(SessionOptions::default()).unwrap();
    match s.query_outcome("SELECT k FROM t", &[]) {
        Ok(_) => panic!("SELECT over an unregistered host type succeeded, want XX002"),
        Err(e) => assert_eq!(e.code(), "XX002", "{}", e.message()),
    }
    drop(s);
    drop(db);
    let _ = std::fs::remove_file(&path);
}

/// The statements that build host_class_lanes_table.jed. Must match spec/fileformat/verify.rb's
/// HOST_CLASS_LANES_TABLE.
const HOST_CLASS_LANES_GOLDEN_SQL: &[&str] = &[
    "CREATE TYPE lreading AS (t celsius, s lapse)",
    "CREATE TABLE t (c celsius PRIMARY KEY, k kelvin, m money2, s lapse(1), d doc, w tod, xs celsius[], r lreading, \
     p money2(8,2), pw money2(20,4))",
    "INSERT INTO t VALUES ('21.5', '300.25', '19.99', '1 day 1.26 seconds', '{\"a\": 1}', '08:00', '{1.5,NULL}', \
     ROW('-3', '2 hours'), '12.345', '1.23456'), ('-40', NULL, '-0.004', NULL, NULL, '24:00:00', '{}', NULL, '-999999.99', NULL)",
    "CREATE INDEX t_m ON t (m)",
    "CREATE INDEX t_p ON t (p)",
    "CREATE INDEX t_s ON t (s)",
    "CREATE TABLE d (id i32 PRIMARY KEY, c celsius DEFAULT '1.5', m money2 DEFAULT '2.50', \
     s lapse DEFAULT '1 day', j doc DEFAULT '[]')",
    "INSERT INTO d (id) VALUES (1), (2)",
];

/// host_class_lanes_table.jed (format v83, spec/design/builtin-registration.md §7 step 6c item 6d;
/// host-types.md §2.1, §8), built with the layouts example extension's host types of the float,
/// decimal, interval and jsonb classes and its time_io type, and (v89, step 7f) money2(8,2) and
/// money2(20,4) columns in numeric(p,s)'s 4- and 16-byte slots. Mirrors
/// impl/go/host_class_lanes_golden_test.go.
fn host_class_lanes_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: layouts_env(),
        page_size: HOST_LAYOUTS_GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    for sql in HOST_CLASS_LANES_GOLDEN_SQL {
        run(&mut db, sql);
    }
    db
}

/// The Rust core writes host_class_lanes_table.jed byte-identically.
#[test]
fn host_class_lanes_golden_write() {
    let image = host_class_lanes_table_db()
        .to_image(HOST_LAYOUTS_GOLDEN_PAGE_SIZE, 1)
        .unwrap();
    let want = fixture("host_class_lanes_table.jed");
    assert!(
        image == want,
        "host_class_lanes_table.jed: Rust's image differs from the golden ({} vs {} bytes)",
        image.len(),
        want.len()
    );
}

/// The golden opens with the extension, reads back its rows through its keys and indexes, and checks
/// clean at every level; without the extension the file opens but a column of an unregistered type
/// is XX002.
#[test]
fn host_class_lanes_golden_read() {
    let path = PathBuf::from(env!("CARGO_TARGET_TMPDIR")).join(format!(
        "host_class_lanes_golden_{}.jed",
        std::process::id()
    ));
    let _ = std::fs::remove_file(&path);
    std::fs::write(&path, fixture("host_class_lanes_table.jed")).unwrap();
    let db = Database::open_with_options(
        &path,
        jed::OpenOptions {
            environment: layouts_env(),
            ..Default::default()
        },
    )
    .unwrap_or_else(|e| panic!("open: {}", e.message()));
    let mut s = db.session(SessionOptions::default()).unwrap();
    for (sql, want) in [
        (
            "SELECT c, k, m, s, d, w, xs, r FROM t ORDER BY c",
            "-40C|NULL|-0.004|NULL|NULL|24:00:00|{}|NULL; 21.5C|300.25|19.99|1 day 00:00:01.3|{\"a\": 1}|08:00:00|{1.5C,NULL}|(-3C,02:00:00)",
        ),
        ("SELECT w FROM t WHERE c = celsius '21.5'", "08:00:00"),
        ("SELECT c FROM t WHERE m = money2 '19.990'", "21.5C"),
        (
            "SELECT c, p, pw FROM t WHERE p < money2 '0'",
            "-40C|-999999.99|NULL",
        ),
        (
            "SELECT p, pw FROM t ORDER BY p DESC",
            "12.35|1.2346; -999999.99|NULL",
        ),
        (
            "SELECT c FROM t WHERE s = lapse '24 hours 1.3 seconds'",
            "21.5C",
        ),
        (
            "SELECT id, c, m, s, j FROM d ORDER BY id",
            "1|1.5C|2.50|1 day|[]; 2|1.5C|2.50|1 day|[]",
        ),
    ] {
        assert_eq!(joined_rows(&mut s, sql), want, "{sql}");
    }
    for level in [jed::IntegrityLevel::Quick, jed::IntegrityLevel::Full] {
        let report = db
            .integrity_check(
                "main",
                &jed::IntegrityCheckOptions {
                    level,
                    max_findings: crate::Limit::Unlimited,
                    constraints: level == jed::IntegrityLevel::Full,
                    cancel: None,
                },
            )
            .unwrap();
        assert!(
            report.ok() && report.skipped.is_empty(),
            "{level:?}: {:#?} skipped {:#?}",
            report.findings,
            report.skipped
        );
    }
    drop(s);
    drop(db);

    // Without the extension the database opens; a column of an unregistered type is XX002.
    let db = Database::open_with_options(&path, jed::OpenOptions::default())
        .unwrap_or_else(|e| panic!("open without the extension: {}", e.message()));
    let mut s = db.session(SessionOptions::default()).unwrap();
    for sql in [
        "SELECT m FROM t",
        "SELECT d FROM t",
        "SELECT c FROM t",
        "SELECT p FROM t",
    ] {
        assert_eq!(joined_rows(&mut s, sql), "ERROR XX002", "{sql}");
    }
    drop(s);
    drop(db);
    let _ = std::fs::remove_file(&path);
}

/// The statements that build bool_bits_table.jed. Must match spec/fileformat/verify.rb's
/// BOOL_BITS_TABLE.
const BOOL_BITS_GOLDEN_SQL: &[&str] = &[
    "CREATE TABLE t (id i32 PRIMARY KEY, a boolean, b boolean, f flag)",
    "INSERT INTO t SELECT g, g % 3 = 0, CASE WHEN g <= 150 AND g % 9 = 0 THEN NULL ELSE g <= 150 END, \
     CASE WHEN g % 4 = 0 THEN NULL ELSE g % 2 = 1 END FROM generate_series(1, 300) AS s(g)",
];

/// bool_bits_table.jed (format v72, spec/fileformat/format.md "Leaf node" kind 7): 300 rows of three
/// bool columns, one of them the layouts extension's flag, over several 256-byte leaves whose split
/// points the bit regions' saving decides. Mirrors impl/go/host_bool_golden_test.go.
fn bool_bits_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: layouts_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    for sql in BOOL_BITS_GOLDEN_SQL {
        run(&mut db, sql);
    }
    db
}

/// The Rust core writes bool_bits_table.jed byte-identically.
#[test]
fn bool_bits_golden_write() {
    let image = bool_bits_table_db().to_image(GOLDEN_PAGE_SIZE, 1).unwrap();
    let want = fixture("bool_bits_table.jed");
    assert!(
        image == want,
        "bool_bits_table.jed: Rust's image differs from the golden ({} vs {} bytes)",
        image.len(),
        want.len()
    );
}

/// The golden reads back its bits, through a scan, a filter and a key lookup, and checks clean.
#[test]
fn bool_bits_golden_read() {
    let path = PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("bool_bits_golden_{}.jed", std::process::id()));
    let _ = std::fs::remove_file(&path);
    std::fs::write(&path, fixture("bool_bits_table.jed")).unwrap();
    let db = Database::open_with_options(
        &path,
        jed::OpenOptions {
            environment: layouts_env(),
            ..Default::default()
        },
    )
    .unwrap_or_else(|e| panic!("open: {}", e.message()));
    let mut s = db.session(SessionOptions::default()).unwrap();
    for (sql, want) in [
        (
            "SELECT count(*), count(a), count(b), count(f) FROM t",
            "300|300|284|225",
        ),
        ("SELECT count(*) FROM t WHERE a", "100"),
        ("SELECT count(*) FROM t WHERE b", "134"),
        ("SELECT count(*) FROM t WHERE NOT b", "150"),
        ("SELECT count(*) FROM t WHERE f = 'yes'", "150"),
        (
            "SELECT a, b, f FROM t WHERE id IN (8, 9, 151, 299, 300) ORDER BY id",
            "false|true|NULL; true|NULL|yes; false|false|yes; false|false|yes; true|false|NULL",
        ),
    ] {
        let rows = match s
            .query_outcome(sql, &[])
            .unwrap_or_else(|e| panic!("{sql}: {}", e.message()))
        {
            jed::Outcome::Query { rows, .. } => rows,
            jed::Outcome::Statement { .. } => panic!("{sql}: expected rows"),
        };
        let got = rows
            .iter()
            .map(|row| {
                row.iter()
                    .map(|v| match v {
                        Value::Null => "NULL".to_string(),
                        v => v.render(),
                    })
                    .collect::<Vec<_>>()
                    .join("|")
            })
            .collect::<Vec<_>>()
            .join("; ");
        assert_eq!(got, want, "{sql}");
    }
    let report = db
        .integrity_check(
            "main",
            &jed::IntegrityCheckOptions {
                level: jed::IntegrityLevel::Full,
                max_findings: crate::Limit::Unlimited,
                constraints: true,
                cancel: None,
            },
        )
        .unwrap();
    assert!(
        report.ok() && report.skipped.is_empty(),
        "{:#?} skipped {:#?}",
        report.findings,
        report.skipped
    );
    drop(s);
    drop(db);
    let _ = std::fs::remove_file(&path);
}

/// The Rust core writes host_layouts_table.jed byte-identically.
#[test]
fn host_layouts_golden_write() {
    let image = host_layouts_table_db()
        .to_image(HOST_LAYOUTS_GOLDEN_PAGE_SIZE, 1)
        .unwrap();
    let want = fixture("host_layouts_table.jed");
    assert!(
        image == want,
        "host_layouts_table.jed: Rust's image differs from the golden ({} vs {} bytes)",
        image.len(),
        want.len()
    );
}

/// The golden opens with the extension, reads back its rows through its keys and indexes, and checks
/// clean at every level; without the extension the file opens but a column of an unregistered type
/// is XX002.
#[test]
fn host_layouts_golden_read() {
    let path = PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("host_layouts_golden_{}.jed", std::process::id()));
    let _ = std::fs::remove_file(&path);
    std::fs::write(&path, fixture("host_layouts_table.jed")).unwrap();
    let db = Database::open_with_options(
        &path,
        jed::OpenOptions {
            environment: layouts_env(),
            ..Default::default()
        },
    )
    .unwrap_or_else(|e| panic!("open: {}", e.message()));
    let mut s = db.session(SessionOptions::default()).unwrap();
    for (sql, want) in [
        (
            "SELECT id, a, b, c, d, e FROM t WHERE id = '#5'",
            "#5|#-50|#-500|ffffff|ffffffffffffffff|ffffffffffffffffffffffffffffffff",
        ),
        (
            "SELECT id, xs, ys, p, g FROM t ORDER BY id",
            "#-4|{NULL}|{NULL,ffffff}|(,)|NULL; #1|{#1,#2}|{010203}|(#7,aabbcc)|#3; #2|NULL|NULL|NULL|NULL; #3|{}|{}|NULL|#-1; #5|{#5,#-6}|{aabbcc,ddeeff}|(#-1,000000)|#50; #6|{#9223372036854775807}|{800000}|NULL|#-2147483648; #7|{#-9223372036854775808}|NULL|NULL|#0; #8|{#0,#0,#0}|{000000}|(#0,000001)|#1",
        ),
        ("SELECT id FROM t WHERE c = '7fffff'", "#7"),
        (
            "SELECT id FROM t WHERE d > '7000000000000000' ORDER BY d",
            "#7; #6; #5",
        ),
        (
            "SELECT id FROM t WHERE e = '00000000000000000000000000000002'",
            "#2",
        ),
        (
            "SELECT k, v FROM k ORDER BY k",
            "00000a|#3; 000a00|#2; 0a0000|#1",
        ),
        (
            "SELECT id, b, s, bs FROM m ORDER BY id",
            "1|abc|#10|{ab,c}; 2|NULL|#-20|NULL; 3|x|NULL|{NULL,xy}",
        ),
    ] {
        let rows = match s
            .query_outcome(sql, &[])
            .unwrap_or_else(|e| panic!("{sql}: {}", e.message()))
        {
            jed::Outcome::Query { rows, .. } => rows,
            jed::Outcome::Statement { .. } => panic!("{sql}: expected rows"),
        };
        let got = rows
            .iter()
            .map(|row| {
                row.iter()
                    .map(|v| match v {
                        Value::Null => "NULL".to_string(),
                        v => v.render(),
                    })
                    .collect::<Vec<_>>()
                    .join("|")
            })
            .collect::<Vec<_>>()
            .join("; ");
        assert_eq!(got, want, "{sql}");
    }
    for level in [jed::IntegrityLevel::Quick, jed::IntegrityLevel::Full] {
        let report = db
            .integrity_check(
                "main",
                &jed::IntegrityCheckOptions {
                    level,
                    max_findings: crate::Limit::Unlimited,
                    constraints: level == jed::IntegrityLevel::Full,
                    cancel: None,
                },
            )
            .unwrap();
        assert!(
            report.ok() && report.skipped.is_empty(),
            "{level:?}: {:#?} skipped {:#?}",
            report.findings,
            report.skipped
        );
    }
    drop(s);
    drop(db);

    // Without the extension the database opens; a column of an unregistered type is XX002.
    let db = Database::open_with_options(&path, jed::OpenOptions::default())
        .unwrap_or_else(|e| panic!("open without the extension: {}", e.message()));
    let mut s = db.session(SessionOptions::default()).unwrap();
    match s.query_outcome("SELECT id FROM t", &[]) {
        Ok(_) => panic!("SELECT over an unregistered host type succeeded, want XX002"),
        Err(e) => assert_eq!(e.code(), "XX002", "{}", e.message()),
    }
    drop(s);
    drop(db);
    let _ = std::fs::remove_file(&path);
}

/// The statements that build type_directory_table.jed. Must match spec/fileformat/verify.rb's
/// TYPE_DIRECTORY_TABLE.
const TYPE_DIRECTORY_GOLDEN_SQL: &[&str] = &[
    "CREATE TYPE tdpair AS (q numeric(6,2), h tag(2))",
    "CREATE DOMAIN tdcode AS char(3)",
    "CREATE TABLE t (id i32 PRIMARY KEY, name varchar(8), amt numeric(10,2), \
     iv interval day to second(2), ts timestamp(3), tz timestamptz, tags varchar(4)[], r tsrange, \
     p tdpair, c tdcode, k tag(3), sc scaled)",
    "INSERT INTO t VALUES (1, 'alpha', 12.5, '1 day 02:03:04.5', '2024-01-01 12:00:00.125', NULL, \
     '{ab,cd}', NULL, ROW(1.5, 'a'), 'xy', 'ab', NULL), \
     (2, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL, NULL)",
];

/// type_directory_table.jed (format v74, spec/fileformat/format.md *Type directory entry*;
/// layout-classes.md §13.8): every kind of type reference in one catalog — a host type with a
/// class-rule pair and one without a typmod, varchar(n), numeric(p,s), an interval qualifier with a
/// precision, timestamp(p), an array of varchar(n), a range, a composite's fields and a domain's
/// base. Mirrors impl/go/type_directory_golden_test.go.
fn type_directory_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: layouts_env(),
        page_size: HOST_LAYOUTS_GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    for sql in TYPE_DIRECTORY_GOLDEN_SQL {
        run(&mut db, sql);
    }
    db
}

/// The Rust core writes type_directory_table.jed byte-identically.
#[test]
fn type_directory_golden_write() {
    let image = type_directory_table_db()
        .to_image(HOST_LAYOUTS_GOLDEN_PAGE_SIZE, 1)
        .unwrap();
    let want = fixture("type_directory_table.jed");
    assert!(
        image == want,
        "type_directory_table.jed: Rust's image differs from the golden ({} vs {} bytes)",
        image.len(),
        want.len()
    );
}

/// Rows of `sql` as `a|b; c|d`, or `ERROR code` on an error.
fn joined_rows(s: &mut Session, sql: &str) -> String {
    match s.query_outcome(sql, &[]) {
        Err(e) => format!("ERROR {}", e.code()),
        Ok(jed::Outcome::Statement { .. }) => String::new(),
        Ok(jed::Outcome::Query { rows, .. }) => rows
            .iter()
            .map(|row| {
                row.iter()
                    .map(|v| match v {
                        Value::Null => "NULL".to_string(),
                        v => v.render(),
                    })
                    .collect::<Vec<_>>()
                    .join("|")
            })
            .collect::<Vec<_>>()
            .join("; "),
    }
}

/// The golden opens with the extension and reads back every column's type and typmod and its rows;
/// without the extension it opens, the host-typed columns are XX002 and the rest read.
#[test]
fn type_directory_golden_read() {
    let path = PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("type_directory_golden_{}.jed", std::process::id()));
    let _ = std::fs::remove_file(&path);
    std::fs::write(&path, fixture("type_directory_table.jed")).unwrap();
    let db = Database::open_with_options(
        &path,
        jed::OpenOptions {
            environment: layouts_env(),
            ..Default::default()
        },
    )
    .unwrap_or_else(|e| panic!("open: {}", e.message()));
    let mut s = db.session(SessionOptions::default()).unwrap();
    for (sql, want) in [
        (
            "SELECT name, type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal",
            "id|i32; name|varchar(8); amt|decimal(10,2); iv|interval day to second(2); \
             ts|timestamp(3); tz|timestamptz; tags|varchar(4)[]; r|tsrange; p|tdpair; c|tdcode; \
             k|tag(3); sc|scaled",
        ),
        (
            "SELECT name, type FROM jed_type_fields ORDER BY name",
            "h|tag(2); q|decimal(6,2)",
        ),
        (
            "SELECT id, name, amt, iv, ts, tags, p, c, k FROM t ORDER BY id",
            "1|alpha|12.50|1 day 02:03:04.5|2024-01-01 12:00:00.125|{ab,cd}|(1.50,\"a \")|xy |ab ; \
             2|NULL|NULL|NULL|NULL|NULL|NULL|NULL|NULL",
        ),
    ] {
        assert_eq!(joined_rows(&mut s, sql), want, "{sql}");
    }
    drop(s);
    drop(db);

    // Without the extension the database opens: tag and scaled are unavailable (XX002), and the
    // columns of preloaded types read.
    let db = Database::open_with_options(&path, jed::OpenOptions::default())
        .unwrap_or_else(|e| panic!("open without the extension: {}", e.message()));
    let mut s = db.session(SessionOptions::default()).unwrap();
    for sql in ["SELECT k FROM t", "SELECT sc FROM t", "SELECT p FROM t"] {
        assert_eq!(joined_rows(&mut s, sql), "ERROR XX002", "{sql}");
    }
    assert_eq!(
        joined_rows(&mut s, "SELECT id, name, amt FROM t ORDER BY id"),
        "1|alpha|12.50; 2|NULL|NULL"
    );
    drop(s);
    drop(db);
    let _ = std::fs::remove_file(&path);
}

/// A type directory entry no reference uses is `XX001` at load (format.md *Type directory entry*):
/// type_directory_table's catalog, written at a page size that keeps its table entry inline, with
/// column `tz`'s reference (the only use of `timestamptz`) re-pointed at `ts`'s entry (`timestamp`),
/// leaves the `timestamptz` entry unused. The unpatched image loads.
#[test]
fn unused_type_directory_entry_is_rejected() {
    const PS: usize = 4096;
    let image = type_directory_table_db().to_image(PS as u32, 1).unwrap();
    // A column: name ‖ code 26 ‖ flags ‖ u16 directory index ‖ i32 typmod.
    let locate = |name: &[u8]| {
        let mut head = (name.len() as u16).to_be_bytes().to_vec();
        head.extend_from_slice(name);
        head.push(0x1a);
        let at = image
            .windows(head.len())
            .position(|bytes| bytes == head.as_slice())
            .unwrap_or_else(|| panic!("locate column {}", String::from_utf8_lossy(name)));
        at + head.len() + 1
    };
    let (ts, tz) = (locate(b"ts"), locate(b"tz"));
    assert_ne!(image[ts..ts + 2], image[tz..tz + 2]);
    assert!(Database::from_image(&image, layouts_env()).is_ok());
    let mut patched = image.clone();
    patched.copy_within(ts..ts + 2, tz);
    refresh_page_crc_at(&mut patched, tz / PS * PS, PS);
    match Database::from_image(&patched, layouts_env()) {
        Ok(_) => panic!("an unused directory entry must be rejected"),
        Err(error) => {
            assert_eq!(error.code(), "XX001", "{}", error.message());
            assert!(
                error.message().contains("no reference uses it"),
                "{}",
                error.message()
            );
        }
    }
}

// ---- set-returning and window function definitions (format v79–v80) ---------------------------------

/// The unicode and time-zone bundles of [`golden_env`] on a fresh builder.
fn bundles_builder() -> jed::EnvironmentBuilder {
    let path = PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("../../spec/collation/fixtures/unicode.jucd");
    let bytes = std::fs::read(&path).unwrap_or_else(|e| panic!("read {}: {e}", path.display()));
    jed::Environment::builder()
        .load_unicode_data(&bytes)
        .expect("load unicode.jucd")
        .load_time_zone_data(include_bytes!("../../../spec/tz/fixtures/tzdata.jtz"))
        .expect("load tzdata.jtz")
}

/// A row stream of `n` rows, row `i` (1-based) given by `row`.
fn counted_rows(
    n: i64,
    row: impl Fn(i64) -> Vec<Value> + Send + 'static,
) -> Option<Box<dyn jed::HostRows>> {
    let mut i = 0;
    Some(Box::new(move |_ctx: &mut jed::HostContext<'_>| {
        if i >= n {
            return Ok(None);
        }
        i += 1;
        Ok(Some(row(i)))
    }))
}

fn int_of(v: &Value) -> i64 {
    match v {
        Value::Int(n) => *n,
        _ => 0,
    }
}

/// [`golden_env`]'s bundles plus the set-returning kernels `set_function_table.jed`'s definitions
/// bind: `jed.test/k.series(i64, i64) SETOF i64` (its first argument … its second),
/// `jed.test/k.pairs(i64) TABLE(n i64, label text)` and `jed.test/k.recs(i64) SETOF record` (the
/// integer row number in every column).
fn set_golden_env() -> jed::Environment {
    static ENV: std::sync::OnceLock<jed::Environment> = std::sync::OnceLock::new();
    ENV.get_or_init(|| {
        let t = jed::KernelSlot::of_type;
        let kernels = vec![
            jed::Kernel::set_returning(
                "jed.test/k.series",
                vec![t("i64"), t("i64")],
                t("i64"),
                Box::new(|_ctx, a| {
                    let (lo, hi) = (int_of(&a[0]), int_of(&a[1]));
                    Ok(counted_rows(hi - lo + 1, move |i| {
                        vec![Value::Int(lo + i - 1)]
                    }))
                }),
            ),
            jed::Kernel::set_returning(
                "jed.test/k.pairs",
                vec![t("i64")],
                jed::KernelSlot::composite(vec![
                    jed::KernelField::new("n", "i64"),
                    jed::KernelField::new("label", "text"),
                ]),
                Box::new(|_ctx, a| {
                    Ok(counted_rows(int_of(&a[0]), |i| {
                        vec![Value::Int(i), Value::Text("#".to_string())]
                    }))
                }),
            ),
            jed::Kernel::set_returning(
                "jed.test/k.recs",
                vec![t("i64")],
                t("record"),
                Box::new(|ctx, a| {
                    let width = ctx.result_type().num_fields();
                    Ok(counted_rows(int_of(&a[0]), move |i| {
                        vec![Value::Int(i); width]
                    }))
                }),
            ),
        ];
        let mut b = bundles_builder();
        for k in kernels {
            b = b
                .register_kernel(k.volatility(jed::Volatility::Immutable))
                .expect("register a set kernel");
        }
        b.build()
    })
    .clone()
}

/// Set-returning function definitions (format v79, a function entry's returns byte,
/// spec/fileformat/format.md *Function entry*): RETURNS SETOF i64, RETURNS TABLE of two columns and
/// RETURNS SETOF record.
fn set_function_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: set_golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE FUNCTION nums(a i64, b i64) RETURNS SETOF i64 LANGUAGE internal AS 'jed.test/k.series'",
    );
    run(
        &mut db,
        "CREATE FUNCTION labelled(i64) RETURNS TABLE(n i64, label text) LANGUAGE internal AS 'jed.test/k.pairs'",
    );
    run(
        &mut db,
        "CREATE FUNCTION recs(i64) RETURNS SETOF record LANGUAGE internal AS 'jed.test/k.recs'",
    );
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, n i64)");
    run(&mut db, "INSERT INTO t VALUES (1, 2)");
    db
}

/// The `labelled(i64)` function entry body in `set_function_table.jed` (format.md *Function
/// entry*): name, one unnamed i64 parameter, an empty result, returns byte 2 and the columns n i64
/// and label text, kernel jed.test/k.pairs, version 0.
const LABELLED_ENTRY: &[u8] = b"\x00\x08labelled\x00\x01\x00\x00\x03i64\x00\x00\x02\x00\x02\x00\x01n\x00\x03i64\x00\x05label\x00\x04text\x00\x10jed.test/k.pairs\x00\x00\x00\x00";

/// `image` with `patch` applied at `entry`'s offset and its page's checksum refreshed.
fn patched_entry(name: &str, entry: &[u8], patch: &[(usize, u8)]) -> Vec<u8> {
    let mut image = fixture(name);
    let at = image
        .windows(entry.len())
        .position(|bytes| bytes == entry)
        .unwrap_or_else(|| panic!("locate the entry in {name}"));
    for &(offset, byte) in patch {
        image[at + offset] = byte;
    }
    let page_start = at / GOLDEN_PAGE_SIZE as usize * GOLDEN_PAGE_SIZE as usize;
    refresh_test_page_crc(&mut image, page_start);
    image
}

/// The rows of `sql`, each value rendered.
fn rendered_rows(db: &mut Session, sql: &str) -> Vec<Vec<String>> {
    query_rows(db, sql)
        .iter()
        .map(|r| r.iter().map(Value::render).collect())
        .collect()
}

fn golden_err_code(db: &mut Session, sql: &str) -> String {
    match db.query_outcome(sql, &[]) {
        Ok(_) => panic!("{sql:?}: want an error"),
        Err(e) => e.code().to_string(),
    }
}

/// A corrupt set function entry is `XX001` at load: an unknown returns byte, a TABLE entry naming a
/// result type or with no column, a column with an empty name. The unpatched file calls its
/// definitions.
#[test]
fn set_function_entry_corruption_is_rejected() {
    // Offsets in LABELLED_ENTRY: the returns byte at 20, the column count at 21–22, the first
    // column's name length at 23–24.
    for (what, patch) in [
        ("an unknown returns byte", (20, 4)),
        ("a value entry with no result type", (20, 0)),
        ("a TABLE entry with no column", (22, 0)),
        ("a TABLE column with an empty name", (24, 0)),
    ] {
        let image = patched_entry("set_function_table.jed", LABELLED_ENTRY, &[patch]);
        match Database::from_image(&image, set_golden_env()) {
            Ok(_) => panic!("{what}: must be rejected"),
            Err(error) => assert_eq!(error.code(), "XX001", "{what}: {}", error.message()),
        }
    }
    let image = patched_entry("set_function_table.jed", LABELLED_ENTRY, &[]);
    let mut db = Database::from_image(&image, set_golden_env())
        .unwrap_or_else(|e| panic!("unpatched set_function_table.jed: {}", e.message()))
        .session(SessionOptions::default())
        .unwrap();
    assert_eq!(
        rendered_rows(
            &mut db,
            "SELECT (SELECT sum(x) FROM nums(1, 4) AS x), (SELECT string_agg(label, ',') FROM labelled(2)), (SELECT sum(a + b) FROM recs(3) AS r(a i64, b i64))"
        ),
        vec![vec!["10", "#,#", "12"]]
    );
}

/// A file opens without a set definition's kernel; a call of it is `XX002` when it runs, and the
/// definition can be dropped.
#[test]
fn set_function_kernel_missing_on_reopen() {
    let mut db = Database::from_image(&fixture("set_function_table.jed"), golden_env())
        .unwrap_or_else(|e| panic!("the file must open: {}", e.message()))
        .session(SessionOptions::default())
        .unwrap();
    for sql in [
        "SELECT * FROM nums(1, 2)",
        "SELECT * FROM labelled(1)",
        "SELECT * FROM recs(1) AS r(a i64)",
    ] {
        assert_eq!(golden_err_code(&mut db, sql), "XX002", "{sql}");
    }
    run(&mut db, "DROP FUNCTION labelled");
    assert_eq!(
        golden_err_code(&mut db, "SELECT * FROM labelled(1)"),
        "42883",
        "after DROP"
    );
}

/// [`golden_env`]'s bundles plus the window kernels `window_function_table.jed`'s definitions bind:
/// `jed.test/k.rn() → i64` (the position + 1) and `jed.test/k.lag(anyelement, i64) → anyelement`
/// (the value the second argument's rows before).
fn window_golden_env() -> jed::Environment {
    static ENV: std::sync::OnceLock<jed::Environment> = std::sync::OnceLock::new();
    ENV.get_or_init(|| {
        let t = jed::KernelSlot::of_type;
        let kernels = vec![
            jed::Kernel::window(
                "jed.test/k.rn",
                Vec::new(),
                t("i64"),
                Box::new(|w| Ok(Value::Int(w.current_position() + 1))),
            ),
            jed::Kernel::window(
                "jed.test/k.lag",
                vec![t("anyelement"), t("i64")],
                t("anyelement"),
                Box::new(|w| {
                    let n = int_of(&w.arg_current(1)?);
                    Ok(w.arg_in_partition(0, -n, jed::WindowSeek::Current)?
                        .unwrap_or(Value::Null))
                }),
            ),
        ];
        let mut b = bundles_builder();
        for k in kernels {
            b = b
                .register_kernel(k.volatility(jed::Volatility::Immutable))
                .expect("register a window kernel");
        }
        b.build()
    })
    .clone()
}

/// Window function definitions (format v80, a function entry's returns byte 3,
/// spec/fileformat/format.md *Function entry*).
fn window_function_table_db() -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment: window_golden_env(),
        page_size: GOLDEN_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    run(
        &mut db,
        "CREATE FUNCTION rn() RETURNS i64 WINDOW LANGUAGE internal AS 'jed.test/k.rn'",
    );
    run(
        &mut db,
        "CREATE FUNCTION prev(v anyelement, n i64 DEFAULT 1) RETURNS anyelement WINDOW LANGUAGE internal AS 'jed.test/k.lag'",
    );
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, n i64)");
    run(&mut db, "INSERT INTO t VALUES (1, 2)");
    db
}

/// The `rn()` function entry body in `window_function_table.jed` (format.md *Function entry*): name,
/// no parameter, result i64, returns byte 3, kernel jed.test/k.rn, version 0.
const RN_ENTRY: &[u8] = b"\x00\x02rn\x00\x00\x00\x03i64\x03\x00\x0djed.test/k.rn\x00\x00\x00\x00";

/// A corrupt window function entry is `XX001` at load: an unknown returns byte. The unpatched file
/// reads its definitions back and calls them.
#[test]
fn window_function_entry_corruption_is_rejected() {
    // The returns byte is at offset 11 of RN_ENTRY.
    let image = patched_entry("window_function_table.jed", RN_ENTRY, &[(11, 4)]);
    match Database::from_image(&image, window_golden_env()) {
        Ok(_) => panic!("an unknown returns byte must be rejected"),
        Err(error) => assert_eq!(error.code(), "XX001", "{}", error.message()),
    }
    let image = patched_entry("window_function_table.jed", RN_ENTRY, &[]);
    let mut db = Database::from_image(&image, window_golden_env())
        .unwrap_or_else(|e| panic!("unpatched window_function_table.jed: {}", e.message()))
        .session(SessionOptions::default())
        .unwrap();
    run(&mut db, "INSERT INTO t VALUES (2, 5), (3, 7)");
    assert_eq!(
        query_rows(
            &mut db,
            "SELECT id, rn() OVER (ORDER BY id), prev(n) OVER (ORDER BY id), prev(n, 2) OVER (ORDER BY id) FROM t ORDER BY id"
        ),
        vec![
            vec![Value::Int(1), Value::Int(1), Value::Null, Value::Null],
            vec![Value::Int(2), Value::Int(2), Value::Int(2), Value::Null],
            vec![Value::Int(3), Value::Int(3), Value::Int(5), Value::Int(2)],
        ]
    );
    assert_eq!(
        query_rows(
            &mut db,
            "SELECT definition FROM jed_functions WHERE name = 'rn'"
        ),
        vec![vec![Value::Text(
            "CREATE FUNCTION rn() RETURNS i64 LANGUAGE internal WINDOW AS 'jed.test/k.rn'"
                .to_string()
        )]]
    );
}

/// A file opens without a window definition's kernel; a call of it is `XX002` when it runs, a call
/// without OVER is still `42809`, and the definition can be dropped.
#[test]
fn window_function_kernel_missing_on_reopen() {
    let mut db = Database::from_image(&fixture("window_function_table.jed"), golden_env())
        .unwrap_or_else(|e| panic!("the file must open: {}", e.message()))
        .session(SessionOptions::default())
        .unwrap();
    assert_eq!(
        golden_err_code(&mut db, "SELECT rn() OVER () FROM t"),
        "XX002",
        "call"
    );
    assert_eq!(
        golden_err_code(&mut db, "SELECT rn() FROM t"),
        "42809",
        "no OVER"
    );
    run(&mut db, "DROP FUNCTION rn");
    assert_eq!(
        golden_err_code(&mut db, "SELECT rn() OVER () FROM t"),
        "42883",
        "after DROP"
    );
}
