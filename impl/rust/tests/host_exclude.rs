//! EXCLUDE with a host operator (spec/design/builtin-registration.md §7 step 7d, format v87): the
//! parts the corpus cannot reach (CLAUDE.md §7) — registration errors the example extensions do not
//! provoke, a lossy consistent the probe must recheck, a file reopened under another registry (the
//! backing index records the operator's function: a changed one refuses writes until REINDEX), and
//! ALTER COLUMN … TYPE re-resolving the operator. The SQL behavior is
//! spec/conformance/suites/query/host_inet_exclude.test and types/host_gist_exclude_jed.test.
//! Mirrors Go's host_exclude_test.go one-for-one.

use std::sync::Arc;

use jed::integrity_kinds as kinds;
use jed::value::Value;
use jed::{
    Database, Environment, EnvironmentBuilder, HostFunction, HostGistOpclass, HostGistOperator,
    HostIntClass, HostOperator, HostType, IntegrityCheckOptions, IntegrityLevel, MemoryOptions,
    Volatility,
};

use super::host_functions::{create_file, ids, open_file, remove_db, want_host_code, want_host_ok};

const ZONE_COMPONENT: &str = "com.example/zone";

/// A process-unique path for a test database (parallel suites in other worktrees share the temp
/// directory).
fn tmp(name: &str) -> std::path::PathBuf {
    std::path::PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("{}_{name}", std::process::id()))
}

fn int_of(v: &Value) -> i64 {
    match v {
        Value::Int(n) => *n,
        other => other
            .as_host_int()
            .unwrap_or_else(|| panic!("{other:?} is not an integer")),
    }
}

fn ints(db: &mut Database, sql: &str) -> Vec<i64> {
    ids(db, sql).iter().map(int_of).collect()
}

fn zone_type() -> HostType {
    HostType::new_int(
        "zone",
        ZONE_COMPONENT,
        HostIntClass::Int64,
        |s: &str| {
            s.parse::<i64>().map_err(|_| {
                jed::EngineError::new(jed::SqlState::InvalidTextRepresentation, "bad zone")
            })
        },
        |v: i64| v.to_string(),
    )
}

fn zone_fn(name: &str, f: fn(i64, i64) -> bool) -> HostFunction {
    HostFunction::new(
        name,
        vec!["zone", "zone"],
        "boolean",
        Box::new(move |_ctx, args: &[Value]| {
            Ok(Value::Bool(f(int_of(&args[0]), int_of(&args[1]))))
        }),
    )
    .volatility(Volatility::Immutable)
}

/// Register zone (an int64-class type) with `&&` (same tens band; its own commutator, its function
/// at `fn_version` — `no_id` leaves the function without a component identity), `<->` (its own
/// commutator, not in the opclass), `<<` (no commutator) and a GiST opclass zone_ops listing `&&`,
/// `<<` and the type's `=`, whose consistent admits every bound (lossy: the probe must recheck).
fn zone_env(fn_version: u32, no_id: bool) -> Environment {
    let mut same = zone_fn("zone_same", |a, b| a.div_euclid(10) == b.div_euclid(10));
    if !no_id {
        same = same
            .component_id(ZONE_COMPONENT)
            .semantic_version(fn_version);
    }
    let mut b: EnvironmentBuilder = Environment::builder().register_type(zone_type()).unwrap();
    for f in [
        same,
        zone_fn("zone_dist", |a, b| a != b).component_id(ZONE_COMPONENT),
        zone_fn("zone_below", |a, b| a < b).component_id(ZONE_COMPONENT),
    ] {
        b = b.register_function(f).unwrap();
    }
    for o in [
        HostOperator::new("&&", "zone_same", "zone", "zone").commutator("&&"),
        HostOperator::new("<->", "zone_dist", "zone", "zone").commutator("<->"),
        HostOperator::new("<<", "zone_below", "zone", "zone"),
    ] {
        b = b.register_operator(o).unwrap();
    }
    b.register_gist_opclass(
        "zone",
        HostGistOpclass {
            predicate_bounds: Vec::new(),
            ordering: Vec::new(),
            name: "zone_ops".to_string(),
            operators: ["&&", "<<", "="]
                .iter()
                .map(|s| HostGistOperator {
                    symbol: s.to_string(),
                    right: "zone".to_string(),
                })
                .collect(),
            leaf_key: Some(Arc::new(|_: &[u8]| Vec::new())),
            union: Some(Arc::new(|_: &[u8], _: &[u8]| Vec::new())),
            canonical_union: false,
            consistent: Some(Arc::new(|_: &[u8], _: &str, _: &Value| true)),
            component_id: String::new(),
            version: 0,
        },
    )
    .unwrap()
    .build()
}

fn zone_db(env: Environment) -> Database {
    Database::create_memory(MemoryOptions {
        environment: env,
        ..Default::default()
    })
    .unwrap()
}

fn full_check(db: &Database) -> jed::IntegrityReport {
    db.integrity_check(
        "main",
        &IntegrityCheckOptions {
            level: IntegrityLevel::Full,
            max_findings: 0,
            constraints: false,
            cancel: None,
        },
    )
    .unwrap_or_else(|e| panic!("integrity: {}", e.message))
}

/// The probe rechecks every candidate a lossy consistent admits; the registration rules hold.
#[test]
fn host_exclude_recheck_and_rules() {
    let mut db = zone_db(zone_env(1, false));
    want_host_ok(
        &mut db,
        "CREATE TABLE z (id i64 PRIMARY KEY, v zone, EXCLUDE USING gist (v WITH &&))",
    );
    want_host_ok(
        &mut db,
        "INSERT INTO z VALUES (1, '12'), (2, '25'), (3, '31'), (4, NULL)",
    );
    want_host_code(&mut db, "INSERT INTO z VALUES (5, '19')", "23P01");
    want_host_ok(&mut db, "INSERT INTO z VALUES (5, '40')");
    want_host_code(
        &mut db,
        "INSERT INTO z VALUES (6, '55'), (7, '51')",
        "23P01",
    );
    want_host_code(&mut db, "UPDATE z SET v = '33' WHERE id = 1", "23P01");
    want_host_ok(&mut db, "UPDATE z SET v = '18' WHERE id = 1");
    // The type's `=` through the opclass.
    want_host_ok(
        &mut db,
        "CREATE TABLE e (v zone, EXCLUDE USING gist (v zone_ops WITH =))",
    );
    want_host_ok(&mut db, "INSERT INTO e VALUES ('12'), ('13')");
    want_host_code(&mut db, "INSERT INTO e VALUES ('13')", "23P01");
    assert_eq!(ints(&mut db, "SELECT count(*) FROM e WHERE v = '12'"), [1]);
    // Self-commutative but outside the opclass; listed but not its own commutator; no (zone, zone)
    // form; another opclass name.
    want_host_code(
        &mut db,
        "CREATE TABLE bad (v zone, EXCLUDE USING gist (v WITH <->))",
        "42809",
    );
    want_host_code(
        &mut db,
        "CREATE TABLE bad (v zone, EXCLUDE USING gist (v WITH <<))",
        "42809",
    );
    want_host_code(
        &mut db,
        "CREATE TABLE bad (v zone, EXCLUDE USING gist (v WITH ~=))",
        "42883",
    );
    want_host_code(
        &mut db,
        "CREATE TABLE bad (v zone, EXCLUDE USING gist (v other_ops WITH &&))",
        "42704",
    );

    // A function without a component identity cannot be recorded.
    let mut nid = zone_db(zone_env(0, true));
    want_host_code(
        &mut nid,
        "CREATE TABLE bad (v zone, EXCLUDE USING gist (v WITH &&))",
        "42P17",
    );
    want_host_ok(
        &mut nid,
        "CREATE TABLE ok (v zone, EXCLUDE USING gist (v WITH =))",
    );
}

/// `=` in an opclass is the type's own equality: listed over another right type, or on a type
/// without equality, it is 42883.
#[test]
fn host_gist_opclass_equal_registration() {
    let b = Environment::builder()
        .register_type(HostType::new_int(
            "q",
            ZONE_COMPONENT,
            HostIntClass::Int64,
            |s: &str| {
                s.parse::<i64>().map_err(|_| {
                    jed::EngineError::new(jed::SqlState::InvalidTextRepresentation, "bad q")
                })
            },
            |v: i64| v.to_string(),
        ))
        .unwrap();
    let err = b
        .register_gist_opclass(
            "q",
            HostGistOpclass {
                predicate_bounds: Vec::new(),
                ordering: Vec::new(),
                name: "q_ops".to_string(),
                operators: vec![HostGistOperator {
                    symbol: "=".to_string(),
                    right: "i64".to_string(),
                }],
                leaf_key: None,
                union: Some(Arc::new(|_: &[u8], _: &[u8]| Vec::new())),
                canonical_union: false,
                consistent: Some(Arc::new(|_: &[u8], _: &str, _: &Value| true)),
                component_id: String::new(),
                version: 0,
            },
        )
        .err()
        .expect("= over (q, i64) registered");
    assert_eq!(err.code(), "42883", "{}", err.message);
}

fn create_zone_file(path: &std::path::Path) {
    create_file(
        path,
        zone_env(1, false),
        &[
            "CREATE TABLE z (id i64 PRIMARY KEY, v zone, EXCLUDE USING gist (v WITH &&))",
            "INSERT INTO z VALUES (1, '12'), (2, '25')",
        ],
    );
}

/// Reopened under the same registration the constraint holds; under another version of the
/// operator's function writes are XX002 while reads and integrityCheck's other parts go on, until
/// REINDEX re-records it; with the opclass gone the type is unavailable (XX002 for a write).
#[test]
fn host_exclude_reopen() {
    let path = tmp("exclude_host.jed");
    create_zone_file(&path);
    let mut db = open_file(&path, zone_env(1, false));
    want_host_code(&mut db, "INSERT INTO z VALUES (3, '17')", "23P01");
    want_host_ok(&mut db, "INSERT INTO z VALUES (3, '37')");
    let report = full_check(&db);
    assert!(
        report.ok() && report.skipped.is_empty(),
        "integrity: findings {:#?}, skipped {:#?}",
        report.findings,
        report.skipped
    );
    drop(db);

    let mut db = open_file(&path, zone_env(2, false));
    assert_eq!(ints(&mut db, "SELECT id FROM z ORDER BY id"), [1, 2, 3]);
    want_host_code(&mut db, "INSERT INTO z VALUES (4, '47')", "XX002");
    want_host_code(&mut db, "UPDATE z SET v = '38' WHERE id = 3", "XX002");
    let report = full_check(&db);
    assert!(
        report
            .skipped
            .iter()
            .any(|s| s.object == "z_v_excl" && s.reason == kinds::SKIP_MISSING_HOST_FUNCTION),
        "integrity skipped {:#?}, want z_v_excl missing_host_function",
        report.skipped
    );
    want_host_ok(&mut db, "REINDEX INDEX z_v_excl");
    want_host_ok(&mut db, "INSERT INTO z VALUES (4, '47')");
    want_host_code(&mut db, "INSERT INTO z VALUES (5, '41')", "23P01");
    drop(db);

    let mut db = open_file(&path, zone_env(2, false));
    want_host_ok(&mut db, "INSERT INTO z VALUES (5, '57')");
    drop(db);
    let mut db = open_file(&path, zone_env(1, false));
    want_host_code(&mut db, "INSERT INTO z VALUES (6, '67')", "XX002");
    drop(db);

    // The opclass and operators gone: the type is unavailable for a write (host-types.md §9).
    let env = Environment::builder()
        .register_type(zone_type())
        .unwrap()
        .build();
    let mut db = open_file(&path, env);
    assert_eq!(
        ints(&mut db, "SELECT id FROM z WHERE id < 3 ORDER BY id"),
        [1, 2]
    );
    want_host_code(&mut db, "INSERT INTO z VALUES (6, '67')", "XX002");
    drop(db);
    remove_db(&path);
}

/// ALTER COLUMN … TYPE re-resolves the operator under the new type: an i64 `=` element becomes the
/// zone opclass's `=`, recorded and reopened.
#[test]
fn host_exclude_retype() {
    let path = tmp("exclude_retype.jed");
    create_file(
        &path,
        zone_env(1, false),
        &[
            "CREATE TABLE z (id i64 PRIMARY KEY, v i64, EXCLUDE USING gist (v WITH =))",
            "INSERT INTO z VALUES (1, 12), (2, 25)",
            "ALTER TABLE z ALTER COLUMN v TYPE zone USING v::text::zone",
        ],
    );
    let mut db = open_file(&path, zone_env(1, false));
    want_host_code(&mut db, "INSERT INTO z VALUES (3, '12')", "23P01");
    want_host_ok(&mut db, "INSERT INTO z VALUES (3, '13')");
    assert_eq!(ints(&mut db, "SELECT id FROM z WHERE v = '13'"), [3]);
    drop(db);
    remove_db(&path);
}
