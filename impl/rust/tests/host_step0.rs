//! Host seams of layout-classes step 0 the corpus cannot express (spec/design/layout-classes.md §13,
//! CLAUDE.md §7): the inet extension registers no cast to a modified built-in type, only immutable
//! functions, and casts that keep the body, so these use toy host types and functions. Mirrors
//! impl/go/host_step0_test.go one-for-one.

use std::path::PathBuf;
use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering};

use jed::value::Value;
use jed::{
    CastContext, CreateOptions, Database, Decimal, EngineError, Environment, HostCast,
    HostFunction, HostType, MemoryOptions, OpenOptions, Outcome, ScalarType, Session,
    SessionOptions, SqlState, Volatility,
};

/// The toy types and functions of these tests: money2 (body = its text) with an assignment cast to
/// numeric and an explicit cast to timestamp; up (body = its text) and lo (body = its text
/// lowercased) with the implicit cast up → lo, which changes the body.
fn step_env(funcs: Vec<HostFunction>) -> Environment {
    let ident = |s: &str| -> jed::Result<Vec<u8>> { Ok(s.as_bytes().to_vec()) };
    let lower = |s: &str| -> jed::Result<Vec<u8>> { Ok(s.to_lowercase().into_bytes()) };
    let out = |b: &[u8]| String::from_utf8_lossy(b).into_owned();
    let mut b = Environment::builder();
    for ht in [
        HostType::new("money2", "test/money2", ident, out),
        HostType::new("up", "test/up", ident, out),
        HostType::new("lo", "test/lo", lower, out),
    ] {
        b = b
            .register_type(ht)
            .unwrap_or_else(|e| panic!("register type: {}", e.message));
    }
    let mut all = vec![
        HostFunction::new(
            "m2_num",
            vec!["money2"],
            ScalarType::Decimal,
            Box::new(
                |_ctx: &mut jed::HostContext<'_>, a: &[Value]| -> jed::Result<Value> {
                    let body = String::from_utf8_lossy(a[0].host_body().expect("a money2 value"));
                    parse_decimal(&body).map(Value::Decimal)
                },
            ),
        )
        .volatility(Volatility::Immutable),
        // 1.5 seconds after the timestamp epoch, whatever the body.
        HostFunction::new(
            "m2_ts",
            vec!["money2"],
            ScalarType::Timestamp,
            Box::new(
                |_ctx: &mut jed::HostContext<'_>, _: &[Value]| -> jed::Result<Value> {
                    Ok(Value::Timestamp(1_500_000))
                },
            ),
        )
        .volatility(Volatility::Immutable),
        HostFunction::new(
            "to_lo",
            vec!["up"],
            "lo",
            Box::new(
                |_ctx: &mut jed::HostContext<'_>, a: &[Value]| -> jed::Result<Value> {
                    let body = String::from_utf8_lossy(a[0].host_body().expect("an up value"));
                    Ok(Value::host("lo", body.to_lowercase().into_bytes()))
                },
            ),
        )
        .volatility(Volatility::Immutable),
    ];
    all.extend(funcs);
    for f in all {
        b = b
            .register_function(f)
            .unwrap_or_else(|e| panic!("register function: {}", e.message));
    }
    for (src, dst, func, ctx) in [
        ("money2", "numeric", "m2_num", CastContext::Assignment),
        ("money2", "timestamp", "m2_ts", CastContext::Explicit),
        ("up", "lo", "to_lo", CastContext::Implicit),
    ] {
        b = b
            .register_cast(HostCast::new(src, dst, func, ctx))
            .unwrap_or_else(|e| panic!("register cast: {}", e.message));
    }
    b.build()
}

/// A plain decimal literal (`[-]digits[.digits]`), else 22P02.
fn parse_decimal(s: &str) -> jed::Result<Decimal> {
    let (neg, digits) = match s.strip_prefix('-') {
        Some(rest) => (true, rest),
        None => (false, s),
    };
    let (int, frac) = digits.split_once('.').unwrap_or((digits, ""));
    if int.is_empty() || !int.bytes().chain(frac.bytes()).all(|c| c.is_ascii_digit()) {
        return Err(EngineError::new(
            SqlState::InvalidTextRepresentation,
            format!("invalid decimal {s:?}"),
        ));
    }
    Ok(Decimal::from_digits_scale(
        neg,
        &format!("{int}{frac}"),
        frac.len() as u32,
    ))
}

fn db_ext(environment: Environment, stmts: &[&str]) -> Session {
    let mut db = Database::create_memory(MemoryOptions {
        environment,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default());
    for s in stmts {
        db.query_outcome(s, &[])
            .unwrap_or_else(|e| panic!("setup {s:?}: {}", e.message));
    }
    db
}

/// The rows and cost of a query.
fn query(db: &mut Session, sql: &str) -> (Vec<Vec<Value>>, i64) {
    match db
        .query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message))
    {
        Outcome::Query { rows, cost, .. } => (rows, cost),
        Outcome::Statement { .. } => panic!("expected a query result for {sql:?}"),
    }
}

/// The single value of a one-row query, rendered (`NULL` for NULL).
fn step_text(db: &mut Session, sql: &str) -> String {
    let (rows, _) = query(db, sql);
    assert_eq!(rows.len(), 1, "{sql:?} expected exactly one row");
    match &rows[0][0] {
        Value::Null => "NULL".to_string(),
        v => v.render(),
    }
}

fn err_code(db: &mut Session, sql: &str) -> String {
    match db.query_outcome(sql, &[]) {
        Ok(_) => panic!("{sql:?}: expected an error"),
        Err(e) => e.code().to_string(),
    }
}

/// A registered cast to a built-in type written with a modifier coerces the cast function's result
/// to it, as the built-in cast does (host-types.md §5.2) — over a constant (folded) and over a
/// column.
#[test]
fn host_cast_typmod() {
    let mut s = db_ext(
        step_env(Vec::new()),
        &[
            "CREATE TABLE m (id i32 PRIMARY KEY, v money2)",
            "INSERT INTO m VALUES (1, '123.456')",
            "CREATE TABLE n (id i32 PRIMARY KEY, d numeric(6,2))",
        ],
    );
    for (sql, want) in [
        (
            "SELECT CAST('123.456'::money2 AS numeric(6,2))::text",
            "123.46",
        ),
        ("SELECT CAST(v AS numeric(6,2))::text FROM m", "123.46"),
        ("SELECT CAST(v AS numeric)::text FROM m", "123.456"),
        ("SELECT v::numeric(5,0)::text FROM m", "123"),
        (
            "SELECT CAST('x'::money2 AS timestamp(0)) = CAST(CAST('x'::money2 AS timestamp) AS timestamp(0))",
            "true",
        ),
        (
            "SELECT CAST(v AS timestamp(0)) <> CAST(v AS timestamp) FROM m",
            "true",
        ),
        (
            "SELECT CAST(v AS timestamp(1)) = CAST(v AS timestamp) FROM m",
            "true",
        ),
    ] {
        assert_eq!(step_text(&mut s, sql), want, "{sql}");
    }
    assert_eq!(
        err_code(&mut s, "SELECT CAST('123.456'::money2 AS numeric(4,2))"),
        "22003"
    );
    assert_eq!(
        err_code(&mut s, "SELECT CAST(v AS numeric(4,2)) FROM m"),
        "22003"
    );
    // The explicit cast stores into a column declared with a modifier, which it already fits.
    s.query_outcome("INSERT INTO n SELECT id, v::numeric(6,2) FROM m", &[])
        .unwrap_or_else(|e| panic!("insert: {}", e.message));
    assert_eq!(step_text(&mut s, "SELECT d::text FROM n"), "123.46");
}

/// `name(i64) -> i64 = a + 1` with the given volatility, counting its kernel calls.
fn counting_fn(name: &str, v: Volatility, calls: Arc<AtomicUsize>) -> HostFunction {
    HostFunction::new(
        name,
        vec![ScalarType::Int64],
        ScalarType::Int64,
        Box::new(
            move |_ctx: &mut jed::HostContext<'_>, a: &[Value]| -> jed::Result<Value> {
                calls.fetch_add(1, Ordering::Relaxed);
                let Value::Int(x) = &a[0] else {
                    unreachable!("strict + resolved i64 arg")
                };
                Ok(Value::Int(x + 1))
            },
        ),
    )
    .volatility(v)
}

/// An immutable host call over constants folds — called once, at plan time, and charged nothing per
/// row; a stable or volatile one never folds (planner.md §3.7).
#[test]
fn host_fold_volatility() {
    let imm = Arc::new(AtomicUsize::new(0));
    let stable = Arc::new(AtomicUsize::new(0));
    let vol = Arc::new(AtomicUsize::new(0));
    let mut s = db_ext(
        step_env(vec![
            counting_fn("h_imm", Volatility::Immutable, imm.clone()),
            counting_fn("h_stable", Volatility::Stable, stable.clone()),
            counting_fn("h_vol", Volatility::Volatile, vol.clone()),
        ]),
        &[
            "CREATE TABLE t (id i32 PRIMARY KEY)",
            "INSERT INTO t VALUES (1), (2), (3)",
        ],
    );
    let (_, base) = query(&mut s, "SELECT 6 FROM t");
    for (func, calls, want, per_row, explains) in [
        ("h_imm", &imm, 1, false, "output=[6]"),
        ("h_stable", &stable, 3, true, "output=[h_stable(5)]"),
        ("h_vol", &vol, 3, true, "output=[h_vol(5)]"),
    ] {
        let before = calls.load(Ordering::Relaxed);
        let (_, cost) = query(&mut s, &format!("SELECT {func}(5) FROM t"));
        assert_eq!(
            calls.load(Ordering::Relaxed) - before,
            want,
            "{func}: kernel calls"
        );
        assert_eq!(
            cost != base,
            per_row,
            "{func}: cost {cost} against the constant's {base}"
        );
        let (rows, _) = query(
            &mut s,
            &format!("EXPLAIN (VERBOSE, COSTS FALSE) SELECT {func}(5) FROM t"),
        );
        let found = rows
            .iter()
            .flatten()
            .any(|v| !matches!(v, Value::Null) && v.render().contains(explains));
        assert!(found, "{func}: EXPLAIN VERBOSE lacks {explains:?}");
    }
}

/// A process-unique path under Cargo's per-test temp dir, cleared of any earlier run.
fn tmp(name: &str) -> PathBuf {
    let path = PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("host_step0_{}_{name}", std::process::id()));
    remove_db(&path);
    path
}

/// Remove a closed test database and its `<path>.lock/` coordination bundle.
fn remove_db(path: &std::path::Path) {
    let _ = std::fs::remove_file(path);
    let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));
}

/// `geo_hash(i64) -> i64 = a * factor`, IMMUTABLE, under the given component and version.
fn imm_geo(version: u32, factor: i64) -> HostFunction {
    HostFunction::new(
        "geo_hash",
        vec![ScalarType::Int64],
        ScalarType::Int64,
        Box::new(
            move |_ctx: &mut jed::HostContext<'_>, args: &[Value]| -> jed::Result<Value> {
                let Value::Int(a) = &args[0] else {
                    unreachable!("strict + resolved i64 arg")
                };
                Ok(Value::Int(a * factor))
            },
        ),
    )
    .component_id("com.example/geo_hash".to_string())
    .semantic_version(version)
    .volatility(Volatility::Immutable)
}

fn env_with(f: HostFunction) -> Environment {
    Environment::builder()
        .register_function(f)
        .unwrap_or_else(|e| panic!("register: {}", e.message))
        .build()
}

fn open_file(path: &std::path::Path, environment: Environment) -> Database {
    Database::open_with_options(
        path,
        OpenOptions {
            skip_fsync: true,
            environment,
            ..OpenOptions::default()
        },
    )
    .unwrap()
}

/// A persisted CHECK, partial-index predicate and index key whose host call folds still record and
/// verify that dependency (planner.md §3.7, extensibility.md §8.1): a file reopened with a bumped
/// semantic version refuses the writes that evaluate them (XX002).
#[test]
fn host_folded_call_stays_dependency() {
    for (name, stmts) in [
        (
            "check",
            vec!["CREATE TABLE t (id i64 PRIMARY KEY, a i64, CHECK (a < geo_hash(10)))"],
        ),
        (
            "predicate",
            vec![
                "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
                "CREATE INDEX t_a ON t (a) WHERE a < geo_hash(10)",
            ],
        ),
        (
            "key",
            vec![
                "CREATE TABLE t (id i64 PRIMARY KEY, a i64)",
                "CREATE INDEX t_a ON t ((a + geo_hash(1)))",
            ],
        ),
    ] {
        let path = tmp(&format!("folded_dep_{name}.jed"));
        {
            let mut db = Database::create(
                &path,
                CreateOptions {
                    open: OpenOptions {
                        skip_fsync: true,
                        environment: env_with(imm_geo(1, 10)),
                        ..Default::default()
                    },
                    ..Default::default()
                },
            )
            .unwrap();
            for s in stmts.iter().chain(&["INSERT INTO t VALUES (1, 9)"]) {
                db.query_outcome(s, &[])
                    .unwrap_or_else(|e| panic!("{name}: setup {s:?}: {}", e.message));
            }
        }
        {
            let mut db = open_file(&path, env_with(imm_geo(1, 10)));
            db.query_outcome("INSERT INTO t VALUES (2, 5)", &[])
                .unwrap_or_else(|e| panic!("{name}: matching reopen: {}", e.message));
        }
        {
            let mut db = open_file(&path, env_with(imm_geo(2, 10)));
            match db.query_outcome("INSERT INTO t VALUES (3, 1)", &[]) {
                Ok(_) => panic!("{name}: a bumped version accepted the write"),
                Err(e) => assert_eq!(e.code(), "XX002", "{name}: {}", e.message),
            }
        }
        remove_db(&path);
    }
}

/// The implicit cast reconciling two host types runs in every comparison form (host-types.md §5.2)
/// — up → lo lowercases the body, so a match below is found only when the up side is converted.
#[test]
fn host_comparison_converts_values() {
    let mut s = db_ext(
        step_env(Vec::new()),
        &[
            "CREATE TABLE ups (id i32 PRIMARY KEY, v up)",
            "CREATE TABLE los (id i32 PRIMARY KEY, v lo)",
            "INSERT INTO ups VALUES (1, 'ABC'), (2, 'Xy'), (3, NULL)",
            "INSERT INTO los VALUES (1, 'abc'), (2, 'zz'), (3, 'xy')",
        ],
    );
    for (sql, want) in [
        ("SELECT 'ABC'::up = 'abc'::lo", "true"),
        ("SELECT 'ABC'::up IS NOT DISTINCT FROM 'abc'::lo", "true"),
        ("SELECT 'abc'::lo IS DISTINCT FROM 'ABC'::up", "false"),
        ("SELECT NULLIF('ABC'::up, 'abc'::lo)", "NULL"),
        ("SELECT NULLIF('ABC'::up, 'x'::lo)::text", "abc"),
        ("SELECT 'abc'::lo = ANY (ARRAY['ABC'::up, 'Q'::up])", "true"),
        ("SELECT 'ABC'::up = ANY (ARRAY['abc'::lo])", "true"),
        ("SELECT 'xy'::lo <> ALL (ARRAY['XY'::up])", "false"),
        (
            "SELECT count(*) FROM los WHERE v IN (SELECT v FROM ups)",
            "2",
        ),
        (
            "SELECT count(*) FROM los WHERE v = ANY (SELECT v FROM ups)",
            "2",
        ),
        (
            "SELECT count(*) FROM los WHERE v NOT IN (SELECT v FROM ups WHERE v IS NOT NULL)",
            "1",
        ),
        (
            "SELECT count(*) FROM ups WHERE v IN (SELECT v FROM los)",
            "2",
        ),
        (
            "SELECT count(*) FROM los l WHERE l.v IN (SELECT u.v FROM ups u WHERE u.id = l.id)",
            "1",
        ),
        (
            "SELECT count(*) FROM los l WHERE l.v = ANY (SELECT u.v FROM ups u WHERE u.id <= l.id)",
            "2",
        ),
    ] {
        assert_eq!(step_text(&mut s, sql), want, "{sql}");
    }
}
