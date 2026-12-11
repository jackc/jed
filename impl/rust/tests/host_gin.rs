//! Host GIN opclasses (spec/design/builtin-registration.md §7 step 7e, format v88): the parts the
//! corpus cannot reach (CLAUDE.md §7) — registration errors the example extensions do not provoke, a
//! parameter query, the everything mode, long terms cut at 128 bytes, and a file reopened under
//! another registry (the index records its opclass: a changed one is skipped by reads and refuses
//! writes until REINDEX). The SQL behavior is spec/conformance/suites/types/host_gin_opclass_jed.test.
//! Mirrors Go's host_gin_test.go one-for-one.

use std::sync::Arc;

use jed::integrity_kinds as kinds;
use jed::value::Value;
use jed::{
    Database, Environment, EnvironmentBuilder, GinSearchMode, HostFloatClass, HostFunction,
    HostGinOpclass, HostGistOperator, HostOperator, HostType, IntegrityCheckOptions,
    IntegrityLevel, MemoryOptions, Outcome, Volatility,
};

use super::host_functions::{create_file, ids, open_file, remove_db, want_host_code, want_host_ok};

const TAGZ_COMPONENT: &str = "com.example/tagz";

/// A process-unique path for a test database (parallel suites in other worktrees share the temp
/// directory).
fn tmp(name: &str) -> std::path::PathBuf {
    std::path::PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("{}_{name}", std::process::id()))
}

fn body_text(body: &[u8]) -> jed::Result<Vec<u8>> {
    Ok(body.to_vec())
}

fn text_in(s: &str) -> jed::Result<Vec<u8>> {
    body_text(s.as_bytes())
}

fn text_out(body: &[u8]) -> String {
    String::from_utf8_lossy(body).into_owned()
}

/// A body's space-separated words (Go's bytes.Fields over ASCII).
fn split(body: &[u8]) -> Vec<Vec<u8>> {
    body.split(|c| c.is_ascii_whitespace())
        .filter(|w| !w.is_empty())
        .map(<[u8]>::to_vec)
        .collect()
}

fn words(v: &Value) -> Vec<Vec<u8>> {
    split(v.host_body().unwrap_or_default())
}

fn tagz_fn(name: &str, f: fn(&[Vec<u8>], &[Vec<u8>]) -> bool) -> HostFunction {
    HostFunction::new(
        name,
        vec!["tagz", "tagz"],
        "boolean",
        Box::new(move |_ctx, args: &[Value]| {
            Ok(Value::Bool(f(&words(&args[0]), &words(&args[1]))))
        }),
    )
    .volatility(Volatility::Immutable)
    .component_id(TAGZ_COMPONENT)
}

/// Register tagz (varbytes; space-separated words) with `@>` (every word), `&&` (a shared word) and
/// `~~~` (always true), and a GIN opclass tagz_ops at `opclass_version` listing all three: `@>` all,
/// `&&` any, `~~~` everything. `with_opclass` false registers the type and operators only.
fn tagz_env(opclass_version: u32, with_opclass: bool) -> Environment {
    let mut b: EnvironmentBuilder = Environment::builder()
        .register_type(HostType::new("tagz", TAGZ_COMPONENT, text_in, text_out))
        .unwrap();
    for f in [
        tagz_fn("tagz_all", |a, q| q.iter().all(|w| a.contains(w))),
        tagz_fn("tagz_any", |a, q| q.iter().any(|w| a.contains(w))),
        tagz_fn("tagz_true", |_, _| true),
    ] {
        b = b.register_function(f).unwrap();
    }
    for o in [
        HostOperator::new("@>", "tagz_all", "tagz", "tagz"),
        HostOperator::new("&&", "tagz_any", "tagz", "tagz").commutator("&&"),
        HostOperator::new("~~~", "tagz_true", "tagz", "tagz"),
    ] {
        b = b.register_operator(o).unwrap();
    }
    if with_opclass {
        b = b
            .register_gin_opclass(
                "tagz",
                HostGinOpclass {
                    name: "tagz_ops".to_string(),
                    operators: ["@>", "&&", "~~~"]
                        .iter()
                        .map(|s| HostGistOperator {
                            symbol: s.to_string(),
                            right: "tagz".to_string(),
                        })
                        .collect(),
                    extract_value: Some(Arc::new(split)),
                    extract_query: Some(Arc::new(|symbol: &str, q: &Value| match symbol {
                        "@>" => (words(q), GinSearchMode::All),
                        "&&" => (words(q), GinSearchMode::Any),
                        _ => (Vec::new(), GinSearchMode::Everything),
                    })),
                    component_id: String::new(),
                    version: opclass_version,
                },
            )
            .unwrap();
    }
    b.build()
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

fn outcome_rows(db: &mut Database, sql: &str, params: &[Value]) -> Vec<Vec<Value>> {
    match db
        .query_outcome(sql, params)
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message))
    {
        Outcome::Query { rows, .. } => rows,
        Outcome::Statement { .. } => panic!("{sql:?} returned no rows"),
    }
}

/// EXPLAIN's text for `sql`.
fn plan_text(db: &mut Database, sql: &str, params: &[Value]) -> String {
    outcome_rows(db, &format!("EXPLAIN {sql}"), params)
        .iter()
        .flat_map(|r| r.iter().map(|v| v.render() + " "))
        .collect()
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

#[test]
fn host_gin_opclass_registration() {
    let base = || {
        Environment::builder()
            .register_type(HostType::new("tg", "com.example/tg", text_in, text_out))
            .unwrap()
            .register_type(HostType::new_float(
                "fz",
                "com.example/fz",
                HostFloatClass::Float64,
                |_: &str| Ok(0.0),
                |_: f64| String::new(),
            ))
            .unwrap()
    };
    let op = |name: &str, query: bool, operators: Vec<HostGistOperator>| HostGinOpclass {
        name: name.to_string(),
        operators,
        extract_value: Some(Arc::new(|_: &[u8]| Vec::new())),
        extract_query: query.then(|| {
            let q: jed::HostGinExtractQuery =
                Arc::new(|_: &str, _: &Value| (Vec::new(), GinSearchMode::Any));
            q
        }),
        component_id: String::new(),
        version: 0,
    };
    let at = vec![HostGistOperator {
        symbol: "@>".to_string(),
        right: "tg".to_string(),
    }];
    for (case, ty, code, o) in [
        ("unknown type", "nope", "42704", op("x", true, Vec::new())),
        ("empty name", "tg", "42602", op("", true, Vec::new())),
        ("no routines", "tg", "22023", op("x", false, Vec::new())),
        ("unregistered operator", "tg", "42883", op("x", true, at)),
        ("float class", "fz", "0A000", op("x", true, Vec::new())),
    ] {
        let err = base()
            .register_gin_opclass(ty, o)
            .err()
            .unwrap_or_else(|| panic!("{case}: registered, want {code}"));
        assert_eq!(err.code(), code, "{case}: {}", err.message);
    }
    let b = base()
        .register_gin_opclass("tg", op("x", true, Vec::new()))
        .unwrap();
    let err = b
        .register_gin_opclass("tg", op("y", true, Vec::new()))
        .err()
        .expect("a second GIN opclass registered");
    assert_eq!(err.code(), "42710", "duplicate: {}", err.message);
}

/// A parameter query reads the index; the everything mode reads every row; a term past 128 bytes
/// is cut, so two long words sharing their first 128 bytes share a term and the recheck tells them
/// apart.
#[test]
fn host_gin_opclass_queries() {
    let mut db = Database::create_memory(MemoryOptions {
        environment: tagz_env(0, true),
        ..Default::default()
    })
    .unwrap();
    let long = "k".repeat(130);
    want_host_ok(&mut db, "CREATE TABLE g (id i64 PRIMARY KEY, v tagz)");
    want_host_ok(
        &mut db,
        &format!(
            "INSERT INTO g VALUES (1, 'a b'), (2, 'b c'), (3, NULL), (4, '{long}x'), (5, '{long}y')"
        ),
    );
    want_host_ok(
        &mut db,
        "INSERT INTO g SELECT g, ('f' || g::text)::text::tagz FROM generate_series(10, 300) AS s(g)",
    );
    want_host_ok(&mut db, "CREATE INDEX g_v ON g USING gin (v)");
    let params = [Value::Text("b".to_string())];
    let rows = outcome_rows(
        &mut db,
        "SELECT id FROM g WHERE v @> $1::tagz ORDER BY id",
        &params,
    );
    let got: Vec<i64> = rows.iter().map(|r| int_of(&r[0])).collect();
    assert_eq!(got, [1, 2], "param rows");
    let plan = plan_text(&mut db, "SELECT id FROM g WHERE v @> $1::tagz", &params);
    assert!(plan.contains("GIN bound: using g_v"), "param plan {plan}");
    assert_eq!(
        ints(
            &mut db,
            "SELECT id FROM g WHERE v ~~~ 'z' AND id < 10 ORDER BY id"
        ),
        [1, 2, 4, 5],
        "everything rows"
    );
    assert_eq!(
        ints(
            &mut db,
            &format!("SELECT id FROM g WHERE v && '{long}y' ORDER BY id")
        ),
        [5],
        "long-term rows"
    );
    let report = full_check(&db);
    assert!(
        report.ok() && report.skipped.is_empty(),
        "integrity: findings {:#?}, skipped {:#?}",
        report.findings,
        report.skipped
    );
}

/// Reopened under another opclass version the index is skipped by reads (the rows stay right) and
/// refuses writes (XX002) until REINDEX re-records it; with no opclass at all a write is XX002 too.
#[test]
fn host_gin_opclass_reopen() {
    let path = tmp("gin_host.jed");
    create_file(
        &path,
        tagz_env(1, true),
        &[
            "CREATE TABLE g (id i64 PRIMARY KEY, v tagz)",
            "INSERT INTO g VALUES (1, 'a b'), (2, 'b c')",
            "CREATE INDEX g_v ON g USING gin (v tagz_ops)",
        ],
    );
    let mut db = open_file(&path, tagz_env(1, true));
    want_host_ok(&mut db, "INSERT INTO g VALUES (3, 'c d')");
    drop(db);

    let mut db = open_file(&path, tagz_env(2, true));
    assert_eq!(
        ints(&mut db, "SELECT id FROM g WHERE v && 'c' ORDER BY id"),
        [2, 3],
        "stale rows"
    );
    let plan = plan_text(&mut db, "SELECT id FROM g WHERE v && 'c'", &[]);
    assert!(
        !plan.contains("GIN bound"),
        "a stale index was read: {plan}"
    );
    want_host_code(&mut db, "INSERT INTO g VALUES (4, 'e')", "XX002");
    let report = full_check(&db);
    assert!(
        report
            .skipped
            .iter()
            .any(|s| s.object == "g_v" && s.reason == kinds::SKIP_MISSING_HOST_TYPE),
        "integrity skipped {:#?}, want g_v missing_host_type",
        report.skipped
    );
    want_host_ok(&mut db, "REINDEX INDEX g_v");
    want_host_ok(&mut db, "INSERT INTO g VALUES (4, 'e c')");
    assert_eq!(
        ints(&mut db, "SELECT id FROM g WHERE v && 'c' ORDER BY id"),
        [2, 3, 4],
        "rebuilt rows"
    );
    drop(db);

    let mut db = open_file(&path, tagz_env(2, false));
    assert_eq!(
        ints(&mut db, "SELECT id FROM g WHERE v && 'e' ORDER BY id"),
        [4],
        "rows without the opclass"
    );
    want_host_code(&mut db, "INSERT INTO g VALUES (5, 'f')", "XX002");
    drop(db);
    remove_db(&path);
}
