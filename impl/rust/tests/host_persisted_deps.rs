//! Host functions in stored generated columns and domain checks (spec/design/builtin-registration.md
//! §7 step 7a, format v84): the parts the corpus cannot reach (CLAUDE.md §7) — admission without a
//! component identity, and a file reopened under another registry (the function missing, or at
//! another component or version), the rebuilds and the integrity check's skip. The SQL behavior is
//! spec/conformance/suites/types/host_persisted_deps_jed.test. Mirrors Go's
//! host_persisted_deps_test.go one-for-one.

use jed::integrity_kinds as kinds;
use jed::value::Value;
use jed::{
    Database, Environment, HostFunction, HostType, IntegrityCheckOptions, IntegrityLevel,
    Volatility,
};

use super::host_functions::{
    create_file, db_with_ext, geo_hash, geo_hash_coarse, ids, one, open_file, registry, remove_db,
    scaled_geo, unversioned_geo, want_host_code, want_host_ok,
};

/// A process-unique path for a test database (parallel suites in other worktrees share the temp
/// directory).
fn tmp(name: &str) -> std::path::PathBuf {
    std::path::PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("{}_{name}", std::process::id()))
}

fn want_err(db: &mut jed::Session, sql: &str, code: &str) {
    match db.query_outcome(sql, &[]) {
        Ok(_) => panic!("{sql:?} = Ok, want {code}"),
        Err(e) => assert_eq!(e.code(), code, "{sql:?}: {}", e.message),
    }
}

fn run(db: &mut jed::Session, sql: &str) {
    db.query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message));
}

fn ints(db: &mut Database, sql: &str) -> Vec<i64> {
    ids(db, sql)
        .into_iter()
        .map(|v| match v {
            Value::Int(n) => n,
            other => panic!("{sql:?}: {other:?} is not an integer"),
        })
        .collect()
}

/// Version 2 changes the key. Version 3 also rejects an old literal.
/// The function implementations are fixed.
fn label_env(version: u32) -> Environment {
    let ty = HostType::new(
        "label",
        "test/label",
        move |s| {
            if version == 3 && s == "yes" {
                return Err(jed::EngineError::new(
                    jed::SqlState::InvalidTextRepresentation,
                    "invalid label",
                ));
            }
            Ok(s.as_bytes().to_vec())
        },
        |b| String::from_utf8_lossy(b).into_owned(),
    )
    .with_version(version)
    .with_key(move |b| {
        if version == 1 {
            b.to_ascii_lowercase()
        } else {
            b.to_vec()
        }
    });
    let make = HostFunction::new(
        "make_label",
        vec!["text"],
        "label",
        Box::new(|_, args: &[Value]| {
            let Value::Text(s) = &args[0] else {
                unreachable!()
            };
            Ok(Value::host("label", s.as_bytes()))
        }),
    );
    let accepts = HostFunction::new(
        "label_accepts",
        vec!["label", "text"],
        "bool",
        Box::new(|_, args: &[Value]| {
            let Value::Text(s) = &args[1] else {
                unreachable!()
            };
            Ok(Value::Bool(args[0].host_body() == Some(s.as_bytes())))
        }),
    );
    let matches = HostFunction::new(
        "matches_label",
        vec!["anyelement", "label"],
        "bool",
        Box::new(|_, args: &[Value]| {
            Ok(Value::Bool(
                args[1].host_body() == Some(args[0].render().as_bytes()),
            ))
        }),
    );
    let mut b = Environment::builder().register_type(ty).unwrap();
    for f in [make, accepts, matches] {
        b = b
            .register_function(
                f.volatility(Volatility::Immutable)
                    .component_id("test/functions")
                    .semantic_version(1),
            )
            .unwrap();
    }
    b.build()
}

fn skipped(db: &Database) -> Vec<(String, &'static str)> {
    let report = db
        .integrity_check(
            "main",
            &IntegrityCheckOptions {
                level: IntegrityLevel::Full,
                max_findings: 0,
                constraints: true,
                cancel: None,
            },
        )
        .unwrap();
    assert!(report.ok(), "{:?}", report.findings);
    report
        .skipped
        .into_iter()
        .map(|s| (s.object, s.reason))
        .collect()
}

#[test]
fn index_result_type_version() {
    // No column uses label. Only the index function's concrete result pins it.
    let path = tmp("hostfunc_result_type.jed");
    create_file(
        &path,
        label_env(1),
        &[
            "CREATE TABLE t (id i32 PRIMARY KEY, s text)",
            "INSERT INTO t VALUES (1, 'A')",
            "CREATE UNIQUE INDEX labels ON t (make_label(s))",
        ],
    );
    let mut db = open_file(&path, label_env(1));
    want_host_code(&mut db, "INSERT INTO t VALUES (2, 'a')", "23505");
    drop(db);
    let mut db = open_file(&path, label_env(2));
    want_host_ok(&mut db, "CREATE TABLE unrelated (id i32 PRIMARY KEY)");
    assert_eq!(ints(&mut db, "SELECT id FROM t WHERE s = 'A'"), [1]);
    // Full integrity with constraints checks both index agreement and uniqueness.
    let skip = ("labels".to_string(), kinds::SKIP_MISSING_HOST_TYPE);
    assert_eq!(skipped(&db), [skip.clone(), skip]);
    want_host_code(&mut db, "UPDATE t SET s = 'B'", "XX002");
    want_host_ok(&mut db, "REINDEX INDEX labels");
    want_host_ok(&mut db, "INSERT INTO t VALUES (2, 'a')");
    drop(db);
    let mut db = open_file(&path, label_env(2));
    assert!(skipped(&db).is_empty());
    want_host_ok(&mut db, "UPDATE t SET s = 'B' WHERE id = 1");
    want_host_code(&mut db, "UPDATE t SET s = 'a' WHERE id = 1", "23505");
    drop(db);
    remove_db(&path);
}

#[test]
fn concrete_argument_type_version() {
    // A typed literal supplies the only use of label. No result or column has this type.
    let path = tmp("hostfunc_argument_type.jed");
    create_file(
        &path,
        label_env(1),
        &[
            "CREATE TABLE checked (s text CHECK (label_accepts('yes'::label, s)))",
            "CREATE DOMAIN allowed AS text CHECK (label_accepts('yes'::label, VALUE))",
            "CREATE TABLE uses_domain (v allowed)",
            "INSERT INTO checked VALUES ('yes')",
            "INSERT INTO uses_domain VALUES ('yes')",
            // A generic slot next to a concrete one. Only the latter carries an identity.
            "CREATE TABLE derived (s text, ok bool GENERATED ALWAYS AS (matches_label(s, 'yes'::label)) STORED)",
            "INSERT INTO derived (s) VALUES ('yes')",
        ],
    );
    // Detect a changed slot before resolution tries to convert the stored literal.
    let mut db = open_file(&path, label_env(3));
    let err = db
        .query_outcome("INSERT INTO checked VALUES ('yes')", &[])
        .unwrap_err();
    assert_eq!(err.code(), "XX002");
    assert_eq!(
        err.message,
        "stored function type no longer matches the file: label_accepts"
    );
    drop(db);
    let mut db = open_file(&path, label_env(2));
    let skips = skipped(&db);
    assert_eq!(skips.len(), 2, "{skips:?}");
    assert!(
        skips
            .iter()
            .all(|(_, reason)| *reason == kinds::SKIP_MISSING_HOST_FUNCTION)
    );
    want_host_code(&mut db, "INSERT INTO checked VALUES ('yes')", "XX002");
    want_host_code(&mut db, "SELECT 'yes'::allowed", "XX002");
    assert_eq!(ints(&mut db, "SELECT count(*) FROM derived WHERE ok"), [1]);
    want_host_code(&mut db, "UPDATE derived SET s = 'no'", "XX002");
    want_host_code(
        &mut db,
        "ALTER TABLE derived ALTER COLUMN ok TYPE text",
        "XX002",
    );
    drop(db);
    let mut db = open_file(&path, label_env(1));
    want_host_ok(&mut db, "INSERT INTO checked VALUES ('yes')");
    want_host_ok(&mut db, "SELECT 'yes'::allowed");
    want_host_ok(&mut db, "UPDATE derived SET s = 'no'");
    drop(db);
    remove_db(&path);
}

#[test]
fn validate_domain_refreshes_argument_type() {
    let path = tmp("hostfunc_domain_type.jed");
    create_file(
        &path,
        label_env(1),
        &[
            "CREATE DOMAIN allowed AS text",
            "CREATE TABLE t (v allowed)",
            "INSERT INTO t VALUES ('yes')",
            "ALTER DOMAIN allowed ADD CONSTRAINT permitted CHECK (label_accepts('yes'::label, VALUE)) NOT VALID",
        ],
    );
    let mut db = open_file(&path, label_env(2));
    want_host_code(&mut db, "INSERT INTO t VALUES ('yes')", "XX002");
    want_host_ok(
        &mut db,
        "ALTER DOMAIN allowed VALIDATE CONSTRAINT permitted",
    );
    drop(db);
    let mut db = open_file(&path, label_env(2));
    want_host_ok(&mut db, "INSERT INTO t VALUES ('yes')");
    want_host_code(&mut db, "INSERT INTO t VALUES ('no')", "23514");
    drop(db);
    remove_db(&path);
}

#[test]
fn hostfunc_generated_admission() {
    // A stored column takes the index rule: an identity (42P17) and immutability (42P17).
    let mut s = db_with_ext(
        registry(vec![unversioned_geo()]),
        &["CREATE TABLE u (id i64 PRIMARY KEY, a i64)"],
    );
    want_err(
        &mut s,
        "CREATE TABLE t (a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED)",
        "42P17",
    );
    want_err(
        &mut s,
        "ALTER TABLE u ADD COLUMN g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED",
        "42P17",
    );
    // A domain check takes the CHECK rule (an identity), a domain default the DEFAULT rule (none).
    want_err(
        &mut s,
        "CREATE DOMAIN d AS i64 CHECK (geo_hash(VALUE) < 100)",
        "42P17",
    );
    run(&mut s, "CREATE DOMAIN dd AS i64 DEFAULT geo_hash(5)");
    run(&mut s, "CREATE TABLE w (id i64 PRIMARY KEY, b dd)");
    run(&mut s, "INSERT INTO w (id) VALUES (1)");
    assert_eq!(one(&mut s, "SELECT b FROM w"), Value::Int(50));
    let mut v = db_with_ext(
        registry(vec![scaled_geo("com.example/geo_hash", 1, 10)]),
        &["CREATE TABLE u (a i64)"],
    );
    want_err(
        &mut v,
        "CREATE TABLE t (a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED)",
        "42P17",
    );
    // A volatile but versioned function backs a domain check: no volatility gate.
    run(
        &mut v,
        "CREATE DOMAIN d AS i64 CHECK (geo_hash(VALUE) < 100)",
    );
    want_err(&mut v, "SELECT 10::d", "23514");
    let mut i = db_with_ext(
        registry(vec![geo_hash("com.example/geo_hash", 1)]),
        &["CREATE TABLE u (a i64)"],
    );
    // A virtual column refuses a host function as PostgreSQL refuses an extension's (0A000).
    want_err(
        &mut i,
        "CREATE TABLE t (a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) VIRTUAL)",
        "0A000",
    );
    run(
        &mut i,
        "CREATE TABLE t (id i64 PRIMARY KEY, a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED)",
    );
    run(&mut i, "INSERT INTO t (id, a) VALUES (1, 4)");
    assert_eq!(one(&mut i, "SELECT g FROM t"), Value::Int(40));
}

/// Write a file whose stored column `g` is `geo_hash(a)` under v1 (`a * 10`) and whose domain
/// `small`'s check `small_check` is `geo_hash(VALUE) < 100`, holding the row (1, 3, 30, 4).
fn create_generated_file(path: &std::path::Path) {
    create_file(
        path,
        registry(vec![geo_hash("com.example/geo_hash", 1)]),
        &[
            "CREATE DOMAIN small AS i64 CONSTRAINT small_check CHECK (geo_hash(VALUE) < 100)",
            "CREATE TABLE t (id i64 PRIMARY KEY, a i64, g i64 GENERATED ALWAYS AS (geo_hash(a)) STORED, b small)",
            "INSERT INTO t (id, a, b) VALUES (1, 3, 4)",
        ],
    );
}

#[test]
fn hostfunc_generated_reopen_matching() {
    let path = tmp("hostfunc_generated_match.jed");
    create_generated_file(&path);
    let mut db = open_file(&path, registry(vec![geo_hash("com.example/geo_hash", 1)]));
    want_host_ok(&mut db, "INSERT INTO t (id, a, b) VALUES (2, 5, 9)");
    want_host_code(
        &mut db,
        "INSERT INTO t (id, a, b) VALUES (3, 5, 10)",
        "23514",
    );
    want_host_ok(&mut db, "UPDATE t SET a = 6 WHERE id = 2");
    assert_eq!(ints(&mut db, "SELECT g FROM t ORDER BY id"), [30, 60]);
    drop(db);
    remove_db(&path);
}

#[test]
fn hostfunc_generated_reopen_missing() {
    let path = tmp("hostfunc_generated_missing.jed");
    create_generated_file(&path);
    let mut db = open_file(&path, Environment::default());
    // Reads never resolve the expression or the check: the stored value is read as stored.
    assert_eq!(ints(&mut db, "SELECT g FROM t"), [30]);
    // A write computing g, or applying the domain, cannot resolve them (42883).
    want_host_code(&mut db, "INSERT INTO t (id, a) VALUES (2, 1)", "42883");
    want_host_code(&mut db, "UPDATE t SET a = 1", "42883");
    want_host_code(&mut db, "UPDATE t SET b = 1", "42883");
    want_host_code(&mut db, "SELECT 1::small", "42883");
    // An UPDATE assigning neither recomputes nothing and applies no domain.
    want_host_ok(&mut db, "UPDATE t SET id = 5");
    want_host_ok(&mut db, "DELETE FROM t");
    drop(db);
    remove_db(&path);
}

#[test]
fn hostfunc_generated_reopen_mismatch() {
    let cases: [(&str, fn() -> HostFunction); 2] = [
        ("version", || geo_hash("com.example/geo_hash", 2)),
        ("component", || geo_hash("org.other/geo_hash", 1)),
    ];
    for (name, func) in cases {
        let path = tmp(&format!("hostfunc_generated_mismatch_{name}.jed"));
        create_generated_file(&path);
        let mut db = open_file(&path, registry(vec![func()]));
        // Every write that computes the stale column is refused before mutating anything.
        want_host_code(&mut db, "INSERT INTO t (id, a) VALUES (2, 1)", "XX002");
        want_host_code(&mut db, "UPDATE t SET a = 1", "XX002");
        want_host_code(
            &mut db,
            "INSERT INTO t (id, a) VALUES (1, 2) ON CONFLICT (id) DO UPDATE SET a = 9",
            "XX002",
        );
        want_host_code(
            &mut db,
            "MERGE INTO t USING (SELECT 1 AS k) s ON t.id = s.k WHEN MATCHED THEN UPDATE SET a = 9",
            "XX002",
        );
        assert_eq!(ints(&mut db, "SELECT a FROM t"), [3], "{name}");
        // Applying the stale domain check is refused too, in a write and in a cast.
        want_host_code(&mut db, "UPDATE t SET b = 1", "XX002");
        want_host_code(&mut db, "SELECT 1::small", "XX002");
        // Reads, an UPDATE touching neither, and DELETE cost nothing.
        assert_eq!(ints(&mut db, "SELECT g FROM t"), [30], "{name}");
        want_host_ok(&mut db, "UPDATE t SET id = 5");
        want_host_ok(&mut db, "DELETE FROM t");
        drop(db);
        remove_db(&path);
    }
}

#[test]
fn hostfunc_generated_rebuild() {
    let path = tmp("hostfunc_generated_rebuild.jed");
    create_generated_file(&path);
    let v2 = || registry(vec![geo_hash_coarse("com.example/geo_hash", 2)]);
    let mut db = open_file(&path, v2());
    // SET EXPRESSION recomputes every row under the current implementation and records it.
    want_host_ok(
        &mut db,
        "ALTER TABLE t ALTER COLUMN g SET EXPRESSION AS (geo_hash(a))",
    );
    assert_eq!(ints(&mut db, "SELECT g FROM t"), [0], "3 / 10");
    // The domain check is re-added in one transaction: DROP, then ADD validating every value.
    want_host_code(&mut db, "UPDATE t SET b = 1", "XX002");
    want_host_ok(&mut db, "BEGIN");
    want_host_ok(&mut db, "ALTER DOMAIN small DROP CONSTRAINT small_check");
    want_host_ok(
        &mut db,
        "ALTER DOMAIN small ADD CONSTRAINT small_check CHECK (geo_hash(VALUE) < 100)",
    );
    want_host_ok(&mut db, "COMMIT");
    want_host_ok(&mut db, "INSERT INTO t (id, a, b) VALUES (2, 25, 999)");
    want_host_code(
        &mut db,
        "INSERT INTO t (id, a, b) VALUES (3, 25, 1000)",
        "23514",
    );
    drop(db);
    // Both persisted the v2 dependency: v2 writes, and v1 is now the stale one.
    let mut db = open_file(&path, v2());
    want_host_ok(&mut db, "INSERT INTO t (id, a, b) VALUES (4, 40, 1)");
    drop(db);
    let mut db = open_file(&path, registry(vec![geo_hash("com.example/geo_hash", 1)]));
    want_host_code(&mut db, "INSERT INTO t (id, a) VALUES (5, 1)", "XX002");
    want_host_code(&mut db, "SELECT 1::small", "XX002");
    drop(db);
    remove_db(&path);
}

#[test]
fn hostfunc_domain_validate_recollects() {
    let path = tmp("hostfunc_domain_validate.jed");
    create_file(
        &path,
        registry(vec![geo_hash("com.example/geo_hash", 1)]),
        &[
            "CREATE DOMAIN small AS i64",
            "CREATE TABLE t (id i64 PRIMARY KEY, b small)",
            "INSERT INTO t VALUES (1, 4)",
            "ALTER DOMAIN small ADD CONSTRAINT c CHECK (geo_hash(VALUE) < 100) NOT VALID",
        ],
    );
    let v2 = || registry(vec![geo_hash_coarse("com.example/geo_hash", 2)]);
    let mut db = open_file(&path, v2());
    want_host_code(&mut db, "SELECT 1::small", "XX002");
    // VALIDATE checks every value under the current implementation, so it records it.
    want_host_ok(&mut db, "ALTER DOMAIN small VALIDATE CONSTRAINT c");
    want_host_ok(&mut db, "INSERT INTO t VALUES (2, 999)");
    drop(db);
    let mut db = open_file(&path, v2());
    want_host_ok(&mut db, "SELECT 1::small");
    drop(db);
    remove_db(&path);
}

#[test]
fn hostfunc_generated_retype() {
    let path = tmp("hostfunc_generated_retype.jed");
    create_generated_file(&path);
    // A retype keeps the stored values the recorded implementation computed: refused while stale.
    let mut db = open_file(&path, registry(vec![geo_hash("com.example/geo_hash", 2)]));
    want_host_code(
        &mut db,
        "ALTER TABLE t ALTER COLUMN g TYPE decimal",
        "XX002",
    );
    drop(db);
    // Current, it converts the values and records the dependency of the new resolution.
    let mut db = open_file(&path, registry(vec![geo_hash("com.example/geo_hash", 1)]));
    want_host_ok(&mut db, "ALTER TABLE t ALTER COLUMN g TYPE decimal");
    want_host_ok(&mut db, "INSERT INTO t (id, a) VALUES (2, 7)");
    drop(db);
    let mut db = open_file(&path, registry(vec![geo_hash("com.example/geo_hash", 1)]));
    want_host_ok(&mut db, "INSERT INTO t (id, a) VALUES (3, 8)");
    drop(db);
    remove_db(&path);
}

#[test]
fn hostfunc_domain_integrity_skip() {
    let path = tmp("hostfunc_domain_integrity.jed");
    create_generated_file(&path);
    for (name, env) in [
        ("missing", Environment::default()),
        ("stale", registry(vec![geo_hash("com.example/geo_hash", 2)])),
    ] {
        let db = open_file(&path, env);
        let report = db
            .integrity_check(
                "main",
                &IntegrityCheckOptions {
                    level: IntegrityLevel::Full,
                    max_findings: 0,
                    constraints: true,
                    cancel: None,
                },
            )
            .unwrap_or_else(|e| panic!("{name}: {}", e.message));
        let skipped: Vec<(String, &str)> = report
            .skipped
            .iter()
            .map(|s| (s.object.clone(), s.reason))
            .collect();
        assert!(report.ok(), "{name}: findings {:#?}", report.findings);
        assert_eq!(
            skipped,
            [("t.b".to_string(), kinds::SKIP_MISSING_HOST_FUNCTION)],
            "{name}"
        );
    }
    remove_db(&path);
}

#[test]
fn hostfunc_generated_rename_keeps_deps() {
    let path = tmp("hostfunc_generated_rename.jed");
    create_generated_file(&path);
    let v1 = || registry(vec![geo_hash("com.example/geo_hash", 1)]);
    let mut db = open_file(&path, v1());
    // A rename rewrites the generation text, not its resolution: the column read, the generated
    // column itself and the table.
    want_host_ok(&mut db, "ALTER TABLE t RENAME COLUMN a TO a2");
    want_host_ok(&mut db, "ALTER TABLE t RENAME COLUMN g TO g2");
    want_host_ok(&mut db, "ALTER TABLE t RENAME TO t2");
    want_host_ok(&mut db, "INSERT INTO t2 (id, a2) VALUES (2, 5)");
    // A domain rename keeps its check's dependencies too.
    want_host_ok(&mut db, "ALTER DOMAIN small RENAME TO small2");
    want_host_ok(&mut db, "UPDATE t2 SET b = 9 WHERE id = 2");
    drop(db);
    let mut db = open_file(&path, v1());
    want_host_ok(&mut db, "INSERT INTO t2 (id, a2, b) VALUES (3, 6, 8)");
    want_host_ok(&mut db, "SELECT 1::small2");
    assert_eq!(ints(&mut db, "SELECT g2 FROM t2 ORDER BY id"), [30, 50, 60]);
    drop(db);
    // The recorded dependency is still v1's: v2 is stale.
    let mut db = open_file(&path, registry(vec![geo_hash("com.example/geo_hash", 2)]));
    want_host_code(&mut db, "INSERT INTO t2 (id, a2) VALUES (4, 7)", "XX002");
    want_host_code(&mut db, "SELECT 1::small2", "XX002");
    drop(db);
    remove_db(&path);
}
