//! Generic host functions in persisted expressions (spec/design/builtin-registration.md §7 step 7b,
//! format v85): the parts the corpus cannot reach (CLAUDE.md §7) — a file reopened under another
//! registry, where a dependency names a generic function's slots by spelling: the same registration
//! matches; another version, another component, or the same name with other slots is stale (XX002 on
//! a write, the index skipped by reads); a missing one is 42883 on a write. The SQL behavior is
//! spec/conformance/suites/types/host_persisted_generic_jed.test. Mirrors Go's
//! host_generic_deps_test.go one-for-one.

use jed::integrity_kinds as kinds;
use jed::value::Value;
use jed::{Environment, HostFunction, IntegrityCheckOptions, IntegrityLevel, Volatility};

use super::host_functions::{
    create_file, ids, open_file, registry, remove_db, want_host_code, want_host_ok,
};

/// The component of the generic functions.
pub(crate) const GEN_COMPONENT: &str = "com.example/gen";

/// A process-unique path for a test database (parallel suites in other worktrees share the temp
/// directory).
fn tmp(name: &str) -> std::path::PathBuf {
    std::path::PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("{}_{name}", std::process::id()))
}

fn int_arg(v: &Value) -> i64 {
    match v {
        Value::Int(n) => *n,
        other => unreachable!("an integer argument, got {other:?}"),
    }
}

/// `gen_hash(family:integer) → same_as_input`, `n * 10`, at `component` and `version`.
pub(crate) fn gen_hash(component: &str, version: u32) -> HostFunction {
    HostFunction::new(
        "gen_hash",
        vec!["family:integer"],
        "same_as_input",
        Box::new(|_ctx, args: &[Value]| Ok(Value::Int(int_arg(&args[0]) * 10))),
    )
    .volatility(Volatility::Immutable)
    .component_id(component)
    .semantic_version(version)
}

/// `gen_hash(i64) → i64` under the same identity as [`gen_hash`]: the same name with a concrete
/// signature, which a call over an i64 column resolves to instead.
fn gen_hash_exact(component: &str, version: u32) -> HostFunction {
    HostFunction::new(
        "gen_hash",
        vec!["i64"],
        "i64",
        Box::new(|_ctx, args: &[Value]| Ok(Value::Int(int_arg(&args[0]) * 10))),
    )
    .volatility(Volatility::Immutable)
    .component_id(component)
    .semantic_version(version)
}

/// The first element of an array argument (NULL for an empty array).
fn first_kernel() -> jed::HostKernel {
    Box::new(|_ctx, args: &[Value]| match &args[0] {
        Value::Array(a) => Ok(a.elements.first().cloned().unwrap_or(Value::Null)),
        _ => Ok(Value::Null),
    })
}

/// `gen_first(anyarray) → anyelement`, the first element (NULL for an empty array).
pub(crate) fn gen_first(component: &str, version: u32) -> HostFunction {
    HostFunction::new("gen_first", vec!["anyarray"], "anyelement", first_kernel())
        .volatility(Volatility::Immutable)
        .component_id(component)
        .semantic_version(version)
}

/// `gen_mix(family:integer, i64) → i64`, `a + b`: a generic argument beside a concrete one.
pub(crate) fn gen_mix(version: u32) -> HostFunction {
    HostFunction::new(
        "gen_mix",
        vec!["family:integer", "i64"],
        "i64",
        Box::new(|_ctx, args: &[Value]| Ok(Value::Int(int_arg(&args[0]) + int_arg(&args[1])))),
    )
    .volatility(Volatility::Immutable)
    .component_id(GEN_COMPONENT)
    .semantic_version(version)
}

/// `gen_hash` and `gen_first` at `version`.
fn gen_env(version: u32) -> Environment {
    registry(vec![
        gen_hash(GEN_COMPONENT, version),
        gen_first(GEN_COMPONENT, version),
    ])
}

/// Write a file whose table t has an index over each generic function, a CHECK, a stored generated
/// column over gen_hash, and a column of a domain whose check calls gen_first: rows 1 and 2, and
/// filler rows 100 … 399.
fn create_generic_file(path: &std::path::Path) {
    create_file(
        path,
        gen_env(1),
        &[
            "CREATE DOMAIN firsts AS i64[] CONSTRAINT firsts_check CHECK (gen_first(VALUE) > 0)",
            "CREATE TABLE t (id i64 PRIMARY KEY, a i64, xs i64[], g i64 GENERATED ALWAYS AS (gen_hash(a)) STORED, \
             f firsts, CONSTRAINT t_small CHECK (gen_hash(a) < 100000))",
            "CREATE INDEX t_hash ON t (gen_hash(a))",
            "CREATE INDEX t_first ON t (gen_first(xs))",
            "INSERT INTO t (id, a, xs, f) VALUES (1, 3, '{7,8}', '{1}'), (2, 5, '{9}', '{2}')",
            // Filler rows, so the indexes span more than one leaf.
            "INSERT INTO t (id, a, xs, f) SELECT i, i, ARRAY[i], ARRAY[1] FROM generate_series(100, 399) AS s(i)",
        ],
    );
}

fn ints(db: &mut jed::Database, sql: &str) -> Vec<i64> {
    ids(db, sql).iter().map(int_arg).collect()
}

fn full_check(db: &jed::Database) -> jed::IntegrityReport {
    db.integrity_check(
        "main",
        &IntegrityCheckOptions {
            level: IntegrityLevel::Full,
            max_findings: 0,
            constraints: true,
            cancel: None,
        },
    )
    .unwrap_or_else(|e| panic!("integrity: {}", e.message))
}

#[test]
fn host_generic_deps_reopen_matching() {
    let path = tmp("hostfunc_generic_match.jed");
    create_generic_file(&path);
    let mut db = open_file(&path, gen_env(1));
    // The dependencies match the registration by its slots, so writes maintain the indexes and
    // compute the column and checks.
    want_host_ok(
        &mut db,
        "INSERT INTO t (id, a, xs, f) VALUES (3, 3, '{4}', '{5}')",
    );
    want_host_code(
        &mut db,
        "INSERT INTO t (id, a, xs, f) VALUES (4, 3, '{4}', '{0}')",
        "23514",
    );
    want_host_code(
        &mut db,
        "INSERT INTO t (id, a, xs, f) VALUES (4, 10000, '{4}', '{1}')",
        "23514",
    );
    assert_eq!(
        ints(
            &mut db,
            "SELECT id FROM t WHERE gen_hash(a) = 30 ORDER BY id"
        ),
        [1, 3]
    );
    assert_eq!(
        ints(&mut db, "SELECT id FROM t WHERE gen_first(xs) = 9"),
        [2]
    );
    assert_eq!(
        ints(&mut db, "SELECT g FROM t WHERE id < 100 ORDER BY id"),
        [30, 50, 30]
    );
    // A retype keeps the stored values: the recorded generic dependency resolves, so it proceeds.
    want_host_ok(&mut db, "ALTER TABLE t ALTER COLUMN g TYPE decimal");
    let report = full_check(&db);
    assert!(
        report.ok() && report.skipped.is_empty(),
        "findings {:#?}, skipped {:#?}",
        report.findings,
        report.skipped
    );
    drop(db);
    remove_db(&path);
}

#[test]
fn host_generic_deps_reopen_new_overload() {
    let path = tmp("hostfunc_generic_overload.jed");
    create_generic_file(&path);
    let exact = HostFunction::new(
        "gen_hash",
        vec!["i64"],
        "i64",
        Box::new(|_ctx, _args: &[Value]| Ok(Value::Int(-1))),
    )
    .volatility(Volatility::Immutable)
    .component_id(GEN_COMPONENT)
    .semantic_version(1);
    let env = registry(vec![
        exact,
        gen_hash(GEN_COMPONENT, 1),
        gen_first(GEN_COMPONENT, 1),
    ]);
    let mut db = open_file(&path, env);
    // Fresh SQL picks the new exact overload. The index, generated column and
    // constraint still call the generic one, even though its registry id changed.
    assert_eq!(
        ints(&mut db, "SELECT gen_hash(a) FROM t WHERE id = 1"),
        [-1]
    );
    assert!(ints(&mut db, "SELECT id FROM t WHERE gen_hash(a) = 30").is_empty());
    want_host_ok(&mut db, "INSERT INTO t (id, a) VALUES (3, 7)");
    assert_eq!(ints(&mut db, "SELECT g FROM t WHERE id = 3"), [70]);
    want_host_code(&mut db, "INSERT INTO t (id, a) VALUES (4, 10000)", "23514");
    let report = full_check(&db);
    assert!(report.ok() && report.skipped.is_empty(), "{report:#?}");
    drop(db);
    remove_db(&path);
}

#[test]
fn host_generic_deps_reopen_stale() {
    let cases: [(&str, fn() -> Environment); 3] = [
        ("version", || gen_env(2)),
        ("component", || {
            registry(vec![
                gen_hash("org.other/gen", 1),
                gen_first("org.other/gen", 1),
            ])
        }),
        // The same name, component and version with other slots is another function: a call over
        // an i64 now resolves to the concrete gen_hash(i64), which the family:integer dependency
        // does not name; gen_first(anyarray) is gen_first(i64[]).
        ("slots", || {
            let first = HostFunction::new("gen_first", vec!["i64[]"], "i64", first_kernel())
                .volatility(Volatility::Immutable)
                .component_id(GEN_COMPONENT)
                .semantic_version(1);
            registry(vec![gen_hash_exact(GEN_COMPONENT, 1), first])
        }),
    ];
    for (name, env) in cases {
        let path = tmp(&format!("hostfunc_generic_stale_{name}.jed"));
        create_generic_file(&path);
        let mut db = open_file(&path, env());
        // Reads never resolve the stale dependencies.
        assert_eq!(
            ints(&mut db, "SELECT id FROM t WHERE gen_first(xs) = 9"),
            [2],
            "{name}"
        );
        // Every write maintaining a stale index, generated column, CHECK or domain check is
        // refused before it mutates anything.
        want_host_code(
            &mut db,
            "INSERT INTO t (id, a, xs) VALUES (3, 1, '{1}')",
            "XX002",
        );
        want_host_code(&mut db, "UPDATE t SET a = 4 WHERE id = 1", "XX002");
        want_host_code(&mut db, "SELECT '{1}'::firsts", "XX002");
        assert_eq!(
            ints(&mut db, "SELECT a FROM t WHERE id < 100 ORDER BY id"),
            [3, 5],
            "{name}"
        );
        want_host_code(
            &mut db,
            "ALTER TABLE t ALTER COLUMN g TYPE decimal",
            "XX002",
        );
        if name == "slots" {
            want_host_code(&mut db, "REINDEX INDEX t_hash", "XX002");
        }
        // A DELETE maintains the indexes, so it is refused too (the index rule).
        want_host_code(&mut db, "DELETE FROM t WHERE id = 1", "XX002");
        drop(db);
        remove_db(&path);
    }
}

#[test]
fn host_generic_deps_reopen_missing() {
    let path = tmp("hostfunc_generic_missing.jed");
    create_generic_file(&path);
    let mut db = open_file(&path, Environment::default());
    assert_eq!(
        ints(&mut db, "SELECT g FROM t WHERE id < 100 ORDER BY id"),
        [30, 50]
    );
    want_host_code(
        &mut db,
        "INSERT INTO t (id, a, xs) VALUES (3, 1, '{1}')",
        "42883",
    );
    let report = full_check(&db);
    for obj in ["t_hash", "t_first"] {
        assert!(
            report
                .skipped
                .iter()
                .any(|s| s.object == obj && s.reason == kinds::SKIP_MISSING_HOST_FUNCTION),
            "integrity skipped {:#?}, want {obj} missing_host_function",
            report.skipped
        );
    }
    want_host_code(&mut db, "DELETE FROM t WHERE id = 1", "42883");
    drop(db);
    remove_db(&path);
}

/// REINDEX and the rebuilds re-record the current registration's slots, after which it is the
/// current one and the old one stale.
#[test]
fn host_generic_deps_rebuild() {
    let path = tmp("hostfunc_generic_rebuild.jed");
    create_generic_file(&path);
    let mut db = open_file(&path, gen_env(2));
    for sql in [
        "REINDEX TABLE t",
        "ALTER TABLE t ALTER COLUMN g SET EXPRESSION AS (gen_hash(a))",
        "ALTER TABLE t DROP CONSTRAINT t_small",
        "ALTER TABLE t ADD CONSTRAINT t_small CHECK (gen_hash(a) < 100000)",
        "BEGIN",
        "ALTER DOMAIN firsts DROP CONSTRAINT firsts_check",
        "ALTER DOMAIN firsts ADD CONSTRAINT firsts_check CHECK (gen_first(VALUE) > 0)",
        "COMMIT",
        "INSERT INTO t (id, a, xs, f) VALUES (3, 1, '{1}', '{1}')",
    ] {
        want_host_ok(&mut db, sql);
    }
    drop(db);
    let mut db = open_file(&path, gen_env(2));
    want_host_ok(
        &mut db,
        "INSERT INTO t (id, a, xs, f) VALUES (4, 1, '{1}', '{1}')",
    );
    drop(db);
    let mut db = open_file(&path, gen_env(1));
    want_host_code(
        &mut db,
        "INSERT INTO t (id, a, xs) VALUES (5, 1, '{1}')",
        "XX002",
    );
    drop(db);
    remove_db(&path);
}

/// The integrity check of the `hostfunc_generic_index_table.jed` golden: a generic function's
/// dependency matches by its slots, so with every function registered nothing is skipped, and with
/// gen_mix at another version its index is.
#[test]
fn host_generic_deps_golden_integrity() {
    let image = std::fs::read(
        std::path::PathBuf::from(env!("CARGO_MANIFEST_DIR"))
            .join("../../spec/fileformat/fixtures/hostfunc_generic_index_table.jed"),
    )
    .unwrap();
    let gens = |mix_version: u32| {
        registry(vec![
            gen_hash(GEN_COMPONENT, 1),
            gen_first(GEN_COMPONENT, 1),
            gen_mix(mix_version),
        ])
    };
    for (mix_version, want) in [(1, vec![]), (2, vec!["t_mix_idx"])] {
        let db = jed::Database::from_image(&image, gens(mix_version)).unwrap();
        let report = full_check(&db);
        assert!(report.ok(), "{:#?}", report.findings);
        let got: Vec<(String, &str)> = report
            .skipped
            .iter()
            .map(|s| (s.object.clone(), s.reason))
            .collect();
        let want: Vec<(String, &str)> = want
            .into_iter()
            .map(|o: &str| (o.to_string(), kinds::SKIP_MISSING_HOST_FUNCTION))
            .collect();
        assert_eq!(got, want, "gen_mix v{mix_version}");
    }
}
