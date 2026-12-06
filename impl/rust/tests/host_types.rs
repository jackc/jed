//! The host-type registration surface and the host-value seams the corpus cannot reach
//! (spec/design/host-types.md §2–§9, CLAUDE.md §7): registration errors, parameter binding, the
//! checked kernel result, the version-mismatch verdict, the GiST bound size limit, and the reopen
//! verdict with and without the inet example extension. Mirrors impl/go/host_type_api_test.go and
//! impl/go/hostext/inet/reopen_test.go.

use std::path::PathBuf;
use std::sync::Arc;

use jed::integrity_kinds as kinds;
use jed::value::Value;
use jed::{
    AttachSource, CastContext, CreateOptions, Database, EngineError, Environment, HostFunction,
    HostGistOpclass, HostGistOperator, HostType, IntegrityCheckOptions, MemoryOptions, OpenOptions,
    Outcome, SessionOptions, SqlState,
};

/// A process-unique path under Cargo's per-test temp dir, cleared of any earlier run.
fn tmp(name: &str) -> PathBuf {
    let path = PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("host_types_{}_{name}", std::process::id()));
    let _ = std::fs::remove_file(&path);
    path
}

/// `blob` is a toy host type: its body is its text, its GiST leaf key the whole body.
fn blob_type(version: u32) -> HostType {
    HostType::new(
        "blob",
        "test/blob",
        |s: &str| {
            if s.starts_with('!') {
                return Err(EngineError::new(
                    SqlState::InvalidTextRepresentation,
                    "bad blob",
                ));
            }
            Ok(s.as_bytes().to_vec())
        },
        |b: &[u8]| String::from_utf8_lossy(b).into_owned(),
    )
    .with_version(version)
}

fn state_of<T>(r: jed::Result<T>) -> String {
    match r {
        Ok(_) => String::new(),
        Err(e) => e.code().to_string(),
    }
}

fn inet_env() -> Environment {
    jed::hostext::inet::register(Environment::builder())
        .expect("register inet")
        .build()
}

/// Run `sql` on a fresh session of `db`: rows as `a|b; c|d`, or `ERROR code: message`.
fn run(db: &Database, sql: &str) -> String {
    run_with(db, sql, &[])
}

fn run_with(db: &Database, sql: &str, params: &[Value]) -> String {
    let mut s = db.session(SessionOptions::default());
    match s.query_outcome(sql, params) {
        Err(e) => format!("ERROR {}: {}", e.code(), e.message),
        Ok(Outcome::Statement { .. }) => String::new(),
        Ok(Outcome::Query { rows, .. }) => rows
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

/// The SQLSTATE of running `sql` (empty on success).
fn exec_state(db: &Database, sql: &str, params: &[Value]) -> String {
    let mut s = db.session(SessionOptions::default());
    state_of(s.query_outcome(sql, params))
}

#[test]
fn host_type_registration_errors() {
    let mut b = Environment::builder();
    let input = |_: &str| -> jed::Result<Vec<u8>> { Ok(Vec::new()) };
    let output = |_: &[u8]| String::new();
    for (name, component, want) in [
        ("Blob", "c", "42602"),
        ("9x", "c", "42602"),
        ("text", "c", "42710"),
        ("int4", "c", "42710"),
        ("record", "c", "42710"),
        ("ok", "", "22023"),
    ] {
        let got = state_of(
            b.clone()
                .register_type(HostType::new(name, component, input, output)),
        );
        assert_eq!(got, want, "register_type({name:?}, {component:?})");
    }
    b = b.register_type(blob_type(0)).unwrap();
    assert_eq!(
        state_of(b.clone().register_type(blob_type(0))),
        "42710",
        "duplicate type"
    );

    let functions: Vec<HostFunction> = vec![
        HostFunction::new(
            "blob_text",
            vec!["blob"],
            "text",
            Box::new(|a: &[Value]| {
                Ok(Value::Text(
                    String::from_utf8_lossy(a[0].host_body().unwrap_or_default()).into_owned(),
                ))
            }),
        ),
        HostFunction::new(
            "blob_id",
            vec!["blob"],
            "blob",
            Box::new(|a: &[Value]| Ok(a[0].clone())),
        ),
        HostFunction::new(
            "blob_has",
            vec!["blob", "blob"],
            "bool",
            Box::new(|_: &[Value]| Ok(Value::Bool(true))),
        ),
        HostFunction::new(
            "blob_bad",
            vec!["blob"],
            "blob",
            Box::new(|_: &[Value]| Ok(Value::Text("x".to_string()))),
        ),
    ];
    for f in functions {
        b = b.register_function(f).unwrap();
    }

    for (src, dst, func, want) in [
        ("nope", "text", "blob_text", "42704"),
        ("i32", "text", "blob_text", "0A000"),
        ("blob", "blob", "blob_id", "42P17"),
        ("blob", "text", "missing", "42883"),
        ("blob", "text", "blob_text", ""),
        ("blob", "text", "blob_text", "42710"),
    ] {
        let r = b
            .clone()
            .register_cast(src, dst, func, CastContext::Explicit);
        let got = r
            .as_ref()
            .err()
            .map_or(String::new(), |e| e.code().to_string());
        assert_eq!(got, want, "register_cast({src}, {dst}, {func})");
        if let Ok(next) = r {
            b = next;
        }
    }

    for (sym, func, l, r, want) in [
        ("&", "blob_has", "blob", "blob", "42601"),
        ("=", "blob_has", "blob", "blob", "0A000"),
        ("~", "blob_has", "blob", "blob", "0A000"),
        ("@>", "blob_has", "blob", "nope", "42704"),
        ("@>", "missing", "blob", "blob", "42883"),
        ("@>", "blob_has", "blob", "blob", ""),
        ("@>", "blob_has", "blob", "blob", "42723"),
    ] {
        let res = b.clone().register_operator(sym, func, l, r);
        let got = res
            .as_ref()
            .err()
            .map_or(String::new(), |e| e.code().to_string());
        assert_eq!(got, want, "register_operator({sym}, {func}, {l}, {r})");
        if let Ok(next) = res {
            b = next;
        }
    }

    let opclass = |name: &str, with_union: bool, operators: &[(&str, &str)]| HostGistOpclass {
        name: name.to_string(),
        operators: operators
            .iter()
            .map(|(symbol, right)| HostGistOperator {
                symbol: symbol.to_string(),
                right: right.to_string(),
            })
            .collect(),
        leaf_key: None,
        union: with_union
            .then(|| -> jed::HostGistUnion { Arc::new(|a: &[u8], _: &[u8]| a.to_vec()) }),
        consistent: Some(Arc::new(|_: &[u8], _: &str, _: &Value| true)),
    };
    for (typ, op, want) in [
        ("nope", opclass("x", true, &[]), "42704"),
        ("blob", opclass("", true, &[]), "42602"),
        ("blob", opclass("x", false, &[]), "22023"),
        ("blob", opclass("x", true, &[("&&", "blob")]), "42883"),
        ("blob", opclass("blob_ops", true, &[("@>", "blob")]), ""),
        ("blob", opclass("y", true, &[]), "42710"),
    ] {
        let name = op.name.clone();
        let res = b.clone().register_gist_opclass(typ, op);
        let got = res
            .as_ref()
            .err()
            .map_or(String::new(), |e| e.code().to_string());
        assert_eq!(got, want, "register_gist_opclass({typ}, {name:?})");
        if let Ok(next) = res {
            b = next;
        }
    }

    let db = Database::create_memory(MemoryOptions {
        environment: b.build(),
        ..Default::default()
    })
    .unwrap();
    assert_eq!(run(&db, "CREATE TABLE t (id i32 PRIMARY KEY, v blob)"), "");
    assert_eq!(run(&db, "CREATE INDEX t_v ON t USING gist (v)"), "");
    // Parameters: a host value of the type, or text through the input; another type is 22000.
    let insert = "INSERT INTO t VALUES ((SELECT count(*) FROM t)::i32 + 1, $1)";
    for (arg, want) in [
        (Value::host("blob", b"a".to_vec()), ""),
        (Value::Text("b".to_string()), ""),
        (Value::Text("!b".to_string()), "22P02"),
        (Value::host("other", b"c".to_vec()), "22000"),
    ] {
        assert_eq!(
            exec_state(&db, insert, std::slice::from_ref(&arg)),
            want,
            "bind {arg:?}"
        );
    }
    // A kernel result of another type is 22000 (the checked-result rule).
    assert_eq!(exec_state(&db, "SELECT blob_bad(v) FROM t", &[]), "22000");
    // A table in an attached database cannot use a host type (0A000, as for every user type).
    db.attach("aux", AttachSource::memory(), false).unwrap();
    for (sql, want) in [
        ("CREATE TABLE aux.t (v blob)", "0A000"),
        ("CREATE TABLE aux.u (v blob[])", "0A000"),
        ("CREATE TABLE aux.w (id i32)", ""),
        ("ALTER TABLE aux.w ADD COLUMN v blob", "0A000"),
    ] {
        assert_eq!(exec_state(&db, sql, &[]), want, "{sql}");
    }
    // A leaf bound over 1024 bytes is 54000 at the write.
    let long = |n: usize| [Value::Text("x".repeat(n))];
    assert_eq!(
        exec_state(&db, "INSERT INTO t VALUES (99, $1)", &long(1025)),
        "54000",
        "long bound"
    );
    assert_eq!(
        exec_state(&db, "INSERT INTO t VALUES (99, $1)", &long(1024)),
        "",
        "1024-byte bound"
    );
}

/// A file reopened with a different version of a host type is XX002 for the column, naming both
/// identities (host-types.md §9).
#[test]
fn host_type_version_mismatch() {
    let path = tmp("version.jed");
    let env = |v: u32| -> Environment {
        Environment::builder()
            .register_type(blob_type(v))
            .unwrap()
            .build()
    };
    let db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                environment: env(1),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    for sql in [
        "CREATE TABLE t (id i32 PRIMARY KEY, v blob)",
        "INSERT INTO t VALUES (1, 'a')",
    ] {
        assert_eq!(run(&db, sql), "", "{sql}");
    }
    db.close().unwrap();
    let db = Database::open_with_options(
        &path,
        OpenOptions {
            environment: env(2),
            ..Default::default()
        },
    )
    .unwrap();
    let got = run(&db, "SELECT v FROM t");
    assert!(
        got.starts_with("ERROR XX002: ")
            && got.contains(
                r#"component "test/blob" version 1, but component "test/blob" version 2 is registered"#
            ),
        "got {got}"
    );
    db.close().unwrap();
    let _ = std::fs::remove_file(&path);
}

fn open(path: &PathBuf, environment: Environment) -> Database {
    Database::open_with_options(
        path,
        OpenOptions {
            environment,
            ..Default::default()
        },
    )
    .unwrap_or_else(|e| panic!("open: {}", e.message))
}

fn check_integrity(db: &Database, skips: &[(&str, &str)]) {
    let rep = db
        .integrity_check("main", &IntegrityCheckOptions::default())
        .unwrap_or_else(|e| panic!("integrity: {}", e.message));
    assert!(
        rep.findings.is_empty(),
        "integrity findings: {:#?}",
        rep.findings
    );
    let got: Vec<(&str, &str)> = rep
        .skipped
        .iter()
        .map(|s| (s.object.as_str(), s.reason))
        .collect();
    assert_eq!(got, skips, "integrity skips");
}

/// A host type persists by identity: reopening with the extension sees the data and uses the GiST
/// index; reopening without it makes the type unavailable per object (host-types.md §9).
#[test]
fn inet_reopen_verdict() {
    let path = tmp("inet.jed");
    let db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                environment: inet_env(),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    for sql in [
        "CREATE TABLE hosts (id i32 PRIMARY KEY, addr inet NOT NULL, net cidr, tags inet[], note text)",
        "INSERT INTO hosts VALUES (1, '192.168.1.5/24', '192.168.1.0/24', '{1.2.3.4}', 'a'), (2, '10.1.2.3', '10.0.0.0/8', NULL, 'b'), (3, '::1', NULL, NULL, 'c')",
        "CREATE INDEX hosts_addr ON hosts USING gist (addr inet_ops)",
        "CREATE TABLE other (id i32 PRIMARY KEY)",
        "INSERT INTO other VALUES (1), (2)",
    ] {
        let got = run(&db, sql);
        assert!(!got.starts_with("ERROR"), "{sql}: {got}");
    }
    db.close().unwrap();

    let expect = |db: &Database, sql: &str, want: &str| {
        assert_eq!(run(db, sql), want, "{sql}");
    };

    let db = open(&path, inet_env());
    expect(
        &db,
        "SELECT id, addr, net, tags FROM hosts ORDER BY addr",
        "2|10.1.2.3|10.0.0.0/8|NULL; 1|192.168.1.5/24|192.168.1.0/24|{1.2.3.4}; 3|::1|NULL|NULL",
    );
    expect(&db, "SELECT id FROM hosts WHERE addr << '10.0.0.0/8'", "2");
    db.close().unwrap();

    let db = open(&path, Environment::builder().build());
    let unavailable = r#"ERROR XX002: type "inet" is not available: it is not registered"#;
    expect(&db, "SELECT count(*) FROM hosts", "3");
    expect(
        &db,
        "SELECT id, note FROM hosts ORDER BY id",
        "1|a; 2|b; 3|c",
    );
    expect(&db, "SELECT * FROM hosts", unavailable);
    expect(&db, "SELECT addr FROM hosts", unavailable);
    expect(
        &db,
        "INSERT INTO hosts (id, addr) VALUES (9, NULL)",
        unavailable,
    );
    expect(&db, "DELETE FROM hosts", unavailable);
    expect(&db, "UPDATE hosts SET note = 'z'", unavailable);
    expect(&db, "CREATE INDEX hosts_note ON hosts (note)", unavailable);
    expect(&db, "ALTER TABLE hosts ADD COLUMN extra i32", unavailable);
    expect(&db, "ALTER TABLE hosts RENAME TO h2", unavailable);
    expect(&db, "REINDEX TABLE hosts", unavailable);
    expect(
        &db,
        "SELECT * FROM (SELECT id FROM hosts) s ORDER BY id",
        "1; 2; 3",
    );
    expect(&db, "SELECT count(*) FROM other", "2");
    // A commit while the opclass is unknown rewrites the GiST tree from its unchanged leaves.
    expect(&db, "INSERT INTO other VALUES (3)", "");
    expect(&db, "SELECT count(*) FROM other", "3");
    check_integrity(&db, &[("hosts_addr", kinds::SKIP_MISSING_HOST_TYPE)]);
    db.close().unwrap();

    // The extension is back: the index serves queries again, and the next commit restores the
    // tree's real interior bounds.
    let db = open(&path, inet_env());
    check_integrity(&db, &[]);
    expect(
        &db,
        "SELECT id FROM hosts WHERE addr && '192.168.0.0/16'",
        "1",
    );
    expect(
        &db,
        "INSERT INTO hosts VALUES (4, '192.168.7.7', NULL, NULL, 'd')",
        "",
    );
    expect(
        &db,
        "SELECT id FROM hosts WHERE addr && '192.168.0.0/16' ORDER BY id",
        "1; 4",
    );
    check_integrity(&db, &[]);
    db.close().unwrap();

    let db = open(&path, Environment::builder().build());
    // Dropping the unavailable columns is the one ALTER TABLE allowed; with them gone the table is
    // ordinary again.
    expect(
        &db,
        "ALTER TABLE hosts DROP COLUMN note, DROP COLUMN addr",
        unavailable,
    );
    expect(
        &db,
        "ALTER TABLE hosts DROP COLUMN addr, DROP COLUMN net, DROP COLUMN tags",
        "",
    );
    expect(&db, "INSERT INTO hosts VALUES (9, 'n')", "");
    expect(
        &db,
        "SELECT * FROM hosts ORDER BY id",
        "1|a; 2|b; 3|c; 4|d; 9|n",
    );
    expect(&db, "DROP TABLE hosts", "");
    expect(&db, "SELECT count(*) FROM other", "3");
    check_integrity(&db, &[]);
    db.close().unwrap();
    let _ = std::fs::remove_file(&path);
}

/// A VIRTUAL generated host column stays virtual across a reopen: the flags byte carries bit0
/// generated_virtual (format.md v62/v67), so the value is computed, not read from the NULL slot.
#[test]
fn reopen_virtual_host_column() {
    let path = tmp("virtual.jed");
    let db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                environment: inet_env(),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    for sql in [
        "CREATE TABLE vg (a text, b inet GENERATED ALWAYS AS (a::inet) VIRTUAL, c cidr GENERATED ALWAYS AS (a::cidr) STORED)",
        "INSERT INTO vg (a) VALUES ('10.1.0.0/16')",
    ] {
        let got = run(&db, sql);
        assert!(!got.starts_with("ERROR"), "{sql}: {got}");
    }
    db.close().unwrap();
    let db = open(&path, inet_env());
    for (sql, want) in [
        ("SELECT b, c FROM vg", "10.1.0.0/16|10.1.0.0/16"),
        ("UPDATE vg SET a = '10.2.0.0/16'", ""),
        ("SELECT b, c FROM vg", "10.2.0.0/16|10.2.0.0/16"),
    ] {
        assert_eq!(run(&db, sql), want, "{sql}");
    }
}
