//! Structured error fields (spec/design/error-fields.md) — the `constraint_name` /
//! `table_name` / `column_name` / `data_type_name` diagnostics on `EngineError`, modeled on
//! pgx's `pgconn.PgError`. Out of the conformance corpus's reach (it matches on `code`/prose,
//! never on a structured field — CLAUDE.md §10), so this is the host-API surface test.
//! Mirrored in impl/go/error_fields_test.go and impl/ts/tests/error_fields.test.ts.

use jed::{Database, EngineError, MemoryOptions, Privilege, PrivilegeSet, Session, SessionOptions};

fn db_with(sql: &[&str]) -> Session {
    db_in(MemoryOptions::default(), sql)
}

/// A session over a fresh in-memory database created with `opts`, after running `sql`.
fn db_in(opts: MemoryOptions, sql: &[&str]) -> Session {
    let mut db = Database::create_memory(opts)
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    for s in sql {
        db.query_outcome(s, &[])
            .unwrap_or_else(|e| panic!("setup {s:?}: {}", e.message()));
    }
    db
}

fn err(db: &mut Session, sql: &str) -> EngineError {
    db.query_outcome(sql, &[])
        .expect_err(&format!("expected an error from {sql:?}"))
}

/// 23505 on a PRIMARY KEY reports the derived `<table>_pkey` constraint + the table; the
/// rendered message is unchanged (fields are additive metadata, not a message change).
#[test]
fn unique_violation_primary_key() {
    let mut db = db_with(&[
        "CREATE TABLE t (id i32 PRIMARY KEY)",
        "INSERT INTO t VALUES (1)",
    ]);
    let e = err(&mut db, "INSERT INTO t VALUES (1)");
    assert_eq!(e.code(), "23505");
    assert_eq!(e.constraint_name(), Some("t_pkey"));
    assert_eq!(e.table_name(), Some("t"));
    assert_eq!(e.column_name(), None);
    assert_eq!(
        e.message(),
        "duplicate key value violates unique constraint: t_pkey"
    );
}

/// 23505 on a named UNIQUE index reports the index (= constraint) name.
#[test]
fn unique_violation_secondary_index() {
    let mut db = db_with(&[
        "CREATE TABLE t (id i32 PRIMARY KEY, email text)",
        "CREATE UNIQUE INDEX t_email_key ON t (email)",
        "INSERT INTO t VALUES (1, 'a')",
    ]);
    let e = err(&mut db, "INSERT INTO t VALUES (2, 'a')");
    assert_eq!(e.code(), "23505");
    assert_eq!(e.constraint_name(), Some("t_email_key"));
    assert_eq!(e.table_name(), Some("t"));
}

/// 23514 reports the CHECK constraint + the relation.
#[test]
fn check_violation() {
    let mut db =
        db_with(&["CREATE TABLE t (id i32 PRIMARY KEY, n i32 CONSTRAINT n_pos CHECK (n > 0))"]);
    let e = err(&mut db, "INSERT INTO t VALUES (1, -1)");
    assert_eq!(e.code(), "23514");
    assert_eq!(e.constraint_name(), Some("n_pos"));
    assert_eq!(e.table_name(), Some("t"));
}

/// 23503 (child side) reports the FK constraint + the written table.
#[test]
fn foreign_key_violation_insert() {
    let mut db = db_with(&[
        "CREATE TABLE p (id i32 PRIMARY KEY)",
        "CREATE TABLE c (id i32 PRIMARY KEY, pid i32 CONSTRAINT c_pid_fk REFERENCES p)",
    ]);
    let e = err(&mut db, "INSERT INTO c VALUES (1, 99)");
    assert_eq!(e.code(), "23503");
    assert_eq!(e.constraint_name(), Some("c_pid_fk"));
    assert_eq!(e.table_name(), Some("c"));
}

/// 23503 (parent side) reports the FK constraint + the modified (parent) table.
#[test]
fn foreign_key_violation_delete() {
    let mut db = db_with(&[
        "CREATE TABLE p (id i32 PRIMARY KEY)",
        "CREATE TABLE c (id i32 PRIMARY KEY, pid i32 CONSTRAINT c_pid_fk REFERENCES p)",
        "INSERT INTO p VALUES (1)",
        "INSERT INTO c VALUES (1, 1)",
    ]);
    let e = err(&mut db, "DELETE FROM p WHERE id = 1");
    assert_eq!(e.code(), "23503");
    assert_eq!(e.constraint_name(), Some("c_pid_fk"));
    assert_eq!(e.table_name(), Some("p"));
}

/// 23P01 reports the EXCLUDE constraint (its backing GiST index name) + the table.
#[test]
fn exclusion_violation() {
    let mut db = db_with(&[
        "CREATE TABLE t (id i32 PRIMARY KEY, r i32range, \
         CONSTRAINT t_r_excl EXCLUDE USING gist (r WITH &&))",
        "INSERT INTO t VALUES (1, '[1,5)')",
    ]);
    let e = err(&mut db, "INSERT INTO t VALUES (2, '[3,8)')");
    assert_eq!(e.code(), "23P01");
    assert_eq!(e.constraint_name(), Some("t_r_excl"));
    assert_eq!(e.table_name(), Some("t"));
}

/// 23502 reports the column (unnamed constraint, as in PostgreSQL); the table is stamped at
/// the DML boundary.
#[test]
fn not_null_violation() {
    let mut db = db_with(&["CREATE TABLE t (id i32 PRIMARY KEY, n i32 NOT NULL)"]);
    let e = err(&mut db, "INSERT INTO t VALUES (1, NULL)");
    assert_eq!(e.code(), "23502");
    assert_eq!(e.column_name(), Some("n"));
    assert_eq!(e.table_name(), Some("t"));
    assert_eq!(e.constraint_name(), None);
}

/// 22003 (integer overflow on column store) reports the data type + the table.
#[test]
fn numeric_value_out_of_range() {
    let mut db = db_with(&["CREATE TABLE t (id i32 PRIMARY KEY, n i16)"]);
    let e = err(&mut db, "INSERT INTO t VALUES (1, 99999)");
    assert_eq!(e.code(), "22003");
    assert_eq!(e.data_type_name(), Some("i16"));
    assert_eq!(e.table_name(), Some("t"));
}

/// 22001 (varchar length) reports the type + the column.
#[test]
fn string_data_right_truncation() {
    let mut db = db_with(&["CREATE TABLE t (id i32 PRIMARY KEY, s varchar(3))"]);
    let e = err(&mut db, "INSERT INTO t VALUES (1, 'abcd')");
    assert_eq!(e.code(), "22001");
    assert_eq!(e.data_type_name(), Some("varchar(3)"));
    assert_eq!(e.column_name(), Some("s"));
    assert_eq!(e.table_name(), Some("t"));
}

/// A non-constraint error leaves every structured field unset.
#[test]
fn unrelated_error_has_no_fields() {
    let mut db = db_with(&["CREATE TABLE t (id i32 PRIMARY KEY)"]);
    let e = err(&mut db, "SELECT nonesuch FROM t");
    assert_eq!(e.constraint_name(), None);
    assert_eq!(e.table_name(), None);
    assert_eq!(e.column_name(), None);
    assert_eq!(e.data_type_name(), None);
    assert_eq!(e.detail(), None);
    assert_eq!(e.hint(), None);
}

/// A prepared statement resolves at execute; its name errors still point into the prepared text
/// (spec/design/error-fields.md §10.1).
#[test]
fn prepared_statement_error_has_position() {
    let mut db = db_with(&["CREATE TABLE t (name i32)"]);
    let stmt = db.prepare("SELECT 1, nme FROM t").unwrap();
    let e = db.execute(&stmt, &[]).unwrap_err();
    assert_eq!(e.code(), "42703");
    assert_eq!(e.position(), Some(11));
    assert_eq!(
        e.hint(),
        Some("Perhaps you meant to reference the column \"t.name\".")
    );
}

/// An error that is not about a place in the query carries no position or hint, and stored text
/// (a persisted expression) is parsed without positions (spec/design/error-fields.md §10.1/§10.2).
#[test]
fn position_absent_off_the_named_paths() {
    let mut db = db_with(&["CREATE TABLE t (id i32 PRIMARY KEY)"]);
    let e = err(&mut db, "SELECT 1 / 0");
    assert_eq!(
        (e.code(), e.position(), e.hint().clone()),
        ("22012", None, None)
    );
    let e = jed::parser::parse_expression("'abc").unwrap_err();
    assert_eq!((e.code(), e.position()), ("42601", None));
    let e = jed::parser::parse_expression("a +").unwrap_err();
    assert_eq!((e.code(), e.position()), ("42601", None));
}

/// One case of the shared Detail fixture (spec/errors/detail_cases.txt).
#[derive(Default)]
struct DetailCase {
    name: String,
    setup: Vec<String>,
    default_privileges: Option<String>,
    grants: Vec<(String, String)>,
    revokes: Vec<(String, String)>,
    run: String,
    code: String,
    detail: Option<String>,
    message: Option<String>,
}

fn parse_detail_cases(text: &str) -> Vec<DetailCase> {
    let mut cases: Vec<DetailCase> = Vec::new();
    for line in text.lines() {
        if line.trim().is_empty() || line.starts_with('#') {
            continue;
        }
        if let Some(name) = line.strip_prefix("case: ") {
            cases.push(DetailCase {
                name: name.to_string(),
                ..DetailCase::default()
            });
            continue;
        }
        let c = cases.last_mut().expect("a directive before the first case");
        let priv_obj = |rest: &str| {
            let (p, o) = rest.split_once(' ').expect("PRIV object");
            (p.to_string(), o.to_string())
        };
        if let Some(v) = line.strip_prefix("setup: ") {
            c.setup.push(v.to_string());
        } else if let Some(v) = line.strip_prefix("default_privileges: ") {
            c.default_privileges = Some(v.to_string());
        } else if let Some(v) = line.strip_prefix("grant: ") {
            c.grants.push(priv_obj(v));
        } else if let Some(v) = line.strip_prefix("revoke: ") {
            c.revokes.push(priv_obj(v));
        } else if let Some(v) = line.strip_prefix("run: ") {
            c.run = v.to_string();
        } else if let Some(v) = line.strip_prefix("code: ") {
            c.code = v.to_string();
        } else if let Some(v) = line.strip_prefix("detail: ") {
            c.detail = Some(v.to_string());
        } else if let Some(v) = line.strip_prefix("detail+: ") {
            append_detail_line(&mut c.detail, v);
        } else if let Some(v) = line.strip_prefix("message: ") {
            c.message = Some(v.to_string());
        } else if line != "no-detail" {
            panic!("unknown detail_cases directive: {line}");
        }
    }
    cases
}

/// A `detail+:` directive: append a newline and `line` to the expected Detail (a multi-line
/// Detail, such as the 2BP01 dependent list — error-fields.md §9.11).
fn append_detail_line(detail: &mut Option<String>, line: &str) {
    let d = detail
        .as_mut()
        .expect("a detail+: directive must follow a detail: directive");
    d.push('\n');
    d.push_str(line);
}

fn privilege_set(list: &str) -> PrivilegeSet {
    if list == "-" {
        return PrivilegeSet::EMPTY;
    }
    list.split(',').fold(PrivilegeSet::EMPTY, |set, p| {
        set.with(Privilege::from_name(p.trim()).expect("privilege name"))
    })
}

/// The `Detail` field (spec/design/error-fields.md §9): every case of the shared, language-neutral
/// fixture — the same file the Go and TS cores run, so the text is pinned byte-identical.
#[test]
fn detail_shared_cases() {
    let path = concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/../../spec/errors/detail_cases.txt"
    );
    let text = std::fs::read_to_string(path).expect("read detail_cases.txt");
    let cases = parse_detail_cases(&text);
    assert!(!cases.is_empty());
    let mut failures = Vec::new();
    for c in &cases {
        let setup: Vec<&str> = c.setup.iter().map(String::as_str).collect();
        let mut db = db_with(&setup);
        if let Some(list) = &c.default_privileges {
            db.set_default_privileges(privilege_set(list));
        }
        for (p, o) in &c.grants {
            db.grant(privilege_set(p), o);
        }
        for (p, o) in &c.revokes {
            db.revoke(privilege_set(p), o);
        }
        match db.query_outcome(&c.run, &[]) {
            Ok(_) => failures.push(format!("{}: expected {} but succeeded", c.name, c.code)),
            Err(e) => {
                if let Some(m) = &c.message
                    && &e.message() != m
                {
                    failures.push(format!(
                        "{}: message {:?}, want {:?}",
                        c.name,
                        e.message(),
                        m
                    ));
                }
                if e.code() != c.code || e.detail() != c.detail.as_deref() {
                    failures.push(format!(
                        "{}: got {} {:?} ({}), want {} {:?}",
                        c.name,
                        e.code(),
                        e.detail(),
                        e.message(),
                        c.code,
                        c.detail
                    ));
                }
            }
        }
    }
    assert!(failures.is_empty(), "{}", failures.join("\n"));
}

/// One case of the shared Position/Hint fixture (spec/errors/position_cases.txt).
#[derive(Default)]
struct PositionCase {
    name: String,
    unicode: bool,
    attach: Vec<String>,
    setup: Vec<String>,
    run: String,
    script: bool,
    code: String,
    position: Option<u32>,
    hint: Option<String>,
    detail: Option<String>,
    database: Option<String>,
}

fn parse_position_cases(text: &str) -> Vec<PositionCase> {
    let mut cases: Vec<PositionCase> = Vec::new();
    for line in text.lines() {
        if line.trim().is_empty() || line.starts_with('#') {
            continue;
        }
        if let Some(name) = line.strip_prefix("case: ") {
            cases.push(PositionCase {
                name: name.to_string(),
                ..PositionCase::default()
            });
            continue;
        }
        let c = cases.last_mut().expect("a directive before the first case");
        if let Some(v) = line.strip_prefix("setup: ") {
            c.setup.push(v.to_string());
        } else if let Some(v) = line.strip_prefix("attach: ") {
            c.attach.push(v.to_string());
        } else if let Some(v) = line.strip_prefix("run: ") {
            c.run = v.to_string();
        } else if let Some(v) = line.strip_prefix("script: ") {
            c.run = v.to_string();
            c.script = true;
        } else if let Some(v) = line.strip_prefix("code: ") {
            c.code = v.to_string();
        } else if let Some(v) = line.strip_prefix("position: ") {
            c.position = Some(v.parse().expect("a position number"));
        } else if let Some(v) = line.strip_prefix("hint: ") {
            c.hint = Some(v.to_string());
        } else if let Some(v) = line.strip_prefix("detail: ") {
            c.detail = Some(v.to_string());
        } else if let Some(v) = line.strip_prefix("detail+: ") {
            append_detail_line(&mut c.detail, v);
        } else if let Some(v) = line.strip_prefix("database: ") {
            c.database = Some(v.to_string());
        } else if line == "load-unicode" {
            c.unicode = true;
        } else if line != "no-position" {
            panic!("unknown position_cases directive: {line}");
        }
    }
    cases
}

/// An environment that loaded jed's pinned production Unicode bundle, for a `load-unicode` case.
fn unicode_environment() -> jed::Environment {
    let path = concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/../../spec/collation/fixtures/unicode.jucd"
    );
    let bytes = std::fs::read(path).expect("read unicode.jucd");
    jed::Environment::builder()
        .load_unicode_data(&bytes)
        .expect("load unicode.jucd")
        .build()
}

/// The `Position`, `Hint`, `Detail`, and `DatabaseName` fields (spec/design/error-fields.md
/// §10–§12): every case of the shared, language-neutral fixture — the same file the Go and TS cores
/// run.
#[test]
fn position_hint_shared_cases() {
    let path = concat!(
        env!("CARGO_MANIFEST_DIR"),
        "/../../spec/errors/position_cases.txt"
    );
    let text = std::fs::read_to_string(path).expect("read position_cases.txt");
    let cases = parse_position_cases(&text);
    assert!(!cases.is_empty());
    let unicode = unicode_environment();
    let mut failures = Vec::new();
    for c in &cases {
        let mut opts = MemoryOptions::default();
        if c.unicode {
            opts.environment = unicode.clone();
        }
        let handle = Database::create_memory(opts).unwrap();
        for name in &c.attach {
            handle
                .attach(name, jed::AttachSource::memory(), false)
                .expect("attach");
        }
        let mut db = handle.session(SessionOptions::default()).unwrap();
        for s in &c.setup {
            db.query_outcome(s, &[])
                .unwrap_or_else(|e| panic!("{}: setup {s:?}: {}", c.name, e.message()));
        }
        let result = if c.script {
            db.execute_script(&c.run).map(|_| ())
        } else {
            db.query_outcome(&c.run, &[]).map(|_| ())
        };
        match result {
            Ok(()) => failures.push(format!("{}: expected {} but succeeded", c.name, c.code)),
            Err(e) => {
                if e.code() != c.code
                    || e.position() != c.position
                    || e.hint() != c.hint.as_deref()
                    || e.detail() != c.detail.as_deref()
                    || e.database_name() != c.database.as_deref()
                {
                    failures.push(format!(
                        "{}: got {} {:?} {:?} {:?} {:?} ({}), want {} {:?} {:?} {:?} {:?}",
                        c.name,
                        e.code(),
                        e.position(),
                        e.hint(),
                        e.detail(),
                        e.database_name(),
                        e.message(),
                        c.code,
                        c.position,
                        c.hint,
                        c.detail,
                        c.database
                    ));
                }
            }
        }
    }
    assert!(failures.is_empty(), "{}", failures.join("\n"));
}

/// Floating range errors carry the result/target type; operation underflow and
/// numeric-domain errors remain generic (error-fields.md §5). The public execute
/// API drains the cursor, including errors raised during aggregate evaluation.
#[test]
fn float_overflow_data_types() {
    let cases: &[(&str, &str, Option<&str>)] = &[
        ("add32", "SELECT '3e38'::f32 + '3e38'::f32", Some("f32")),
        ("add64", "SELECT '1e308'::f64 + '1e308'::f64", Some("f64")),
        ("multiply32", "SELECT '3e38'::f32 * 2::f32", Some("f32")),
        ("multiply64", "SELECT '1e308'::f64 * 2::f64", Some("f64")),
        ("exp32_input", "SELECT exp(710::f32)", Some("f64")),
        ("exp64_input", "SELECT exp(710::f64)", Some("f64")),
        (
            "power32_input",
            "SELECT power(10::f32, 400::f32)",
            Some("f64"),
        ),
        (
            "power64_input",
            "SELECT power(10::f64, 400::f64)",
            Some("f64"),
        ),
        ("degrees64", "SELECT degrees('1e308'::f64)", Some("f64")),
        (
            "sum32",
            "SELECT sum(x) FROM (VALUES ('3e38'::f32), ('3e38'::f32)) AS v(x)",
            Some("f32"),
        ),
        (
            "sum64",
            "SELECT sum(x) FROM (VALUES ('1e308'::f64), ('1e308'::f64)) AS v(x)",
            Some("f64"),
        ),
        (
            "avg32",
            "SELECT avg(x) FROM (VALUES ('3e38'::f32), ('3e38'::f32)) AS v(x)",
            Some("f32"),
        ),
        (
            "avg64",
            "SELECT avg(x) FROM (VALUES ('1e308'::f64), ('1e308'::f64)) AS v(x)",
            Some("f64"),
        ),
        (
            "varpop64",
            "SELECT var_pop(x) FROM (VALUES ('1e200'::f64), ('-1e200'::f64)) AS v(x)",
            Some("f64"),
        ),
        (
            "covarpop64",
            "SELECT covar_pop(x,y) FROM (VALUES ('1e200'::f64,'1e200'::f64), ('-1e200'::f64,'-1e200'::f64)) AS v(x,y)",
            Some("f64"),
        ),
        ("narrow32", "SELECT '1e100'::f64::f32", Some("f32")),
        ("decimal32", "SELECT '1e100'::decimal::f32", Some("f32")),
        ("decimal64", "SELECT '1e400'::decimal::f64", Some("f64")),
        (
            "nonfinite_decimal",
            "SELECT 'Infinity'::f64::decimal",
            Some("decimal"),
        ),
        ("text_overflow32", "SELECT '1e100'::f32", Some("f32")),
        ("text_overflow64", "SELECT '1e400'::f64", Some("f64")),
        ("underflow32", "SELECT '1e-30'::f32 * '1e-30'::f32", None),
        ("underflow64", "SELECT '1e-200'::f64 * '1e-200'::f64", None),
        ("underflow_narrow", "SELECT '1e-100'::f64::f32", None),
        ("underflow_decimal", "SELECT '1e-400'::decimal::f64", None),
        ("underflow_text32", "SELECT '1e-100'::f32", Some("f32")),
        ("underflow_text64", "SELECT '1e-400'::f64", Some("f64")),
        ("domain_asin", "SELECT asin(2::f64)", None),
        ("negative_factorial", "SELECT factorial(-1)", None),
        (
            "format_literal_width",
            "SELECT format('%2147483648s', 'x')",
            None,
        ),
        (
            "format_dynamic_width",
            "SELECT format('%*s', 2147483648::i64, 'x')",
            Some("i32"),
        ),
    ];
    for &(name, sql, data_type) in cases {
        let handle = Database::create_memory(MemoryOptions::default()).unwrap();
        let mut db = handle.session(SessionOptions::default()).unwrap();
        let e = db.execute(sql, &[]).expect_err(name);
        assert_eq!(e.code(), "22003", "{name}: {}", e.message());
        assert_eq!(e.data_type_name(), data_type, "{name}: {}", e.message());
    }
}
