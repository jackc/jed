//! The host-type registration surface and the host-value seams the corpus cannot reach
//! (spec/design/host-types.md §2–§9, CLAUDE.md §7): registration errors, parameter binding, the
//! checked kernel result, the version- and layout-mismatch verdicts, the class-specific checks, the GiST bound size limit, and the reopen
//! verdict with and without the inet example extension. Mirrors impl/go/host_type_api_test.go and
//! impl/go/hostext/inet/reopen_test.go.

use std::path::PathBuf;
use std::sync::Arc;

use jed::integrity_kinds as kinds;
use jed::value::Value;
use jed::{
    AttachSource, CastContext, CreateOptions, Database, EngineError, Environment, HostCast,
    HostClass, HostFunction, HostGistOpclass, HostGistOperator, HostIntClass, HostType,
    IntegrityCheckOptions, MemoryOptions, OpenOptions, Outcome, SessionOptions, SqlState,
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
/// The error a host-type mismatch reports: a comparison's operator error, 42883
/// (error-fields.md §10.2), a cast's missing cast, 42846 (as PostgreSQL), or 42804 for an
/// assignment or a non-boolean condition.
fn mismatch_code(sql: &str) -> &'static str {
    if sql.starts_with("SELECT ") && sql.contains(" = ") {
        "42883"
    } else if sql.starts_with("SELECT ") && (sql.contains("::") || sql.contains("CAST(")) {
        "42846"
    } else {
        "42804"
    }
}

fn exec_state(db: &Database, sql: &str, params: &[Value]) -> String {
    let mut s = db.session(SessionOptions::default());
    state_of(s.query_outcome(sql, params))
}

/// The exact error text of generic and prefix operators and of operator registration, which must be
/// byte-identical across cores (CLAUDE.md §8; the corpus checks only SQLSTATEs). Mirrored by
/// TestGenericOperatorMessages (Go) and "generic operator messages" (TS).
#[test]
fn generic_operator_messages() {
    let db = Database::create_memory(MemoryOptions {
        environment: jed::hostext::layouts::register(Environment::builder())
            .expect("register layouts")
            .build(),
        ..MemoryOptions::default()
    })
    .unwrap();
    let at64 = "@".repeat(64);
    let long = format!("SELECT 1 {at64} 2");
    let long_want = format!("ERROR 42601: operator too long at or near \"{at64}\"");
    for (sql, want) in [
        (
            "SELECT 1 <-> 2",
            "ERROR 42883: operator does not exist: i32 <-> i32",
        ),
        (
            "SELECT 'a' <-> 'b'",
            "ERROR 22P02: invalid input syntax for type ord64: \"a\"",
        ),
        (
            "SELECT NULL <-> 1.5",
            "ERROR 42883: operator does not exist: unknown <-> decimal",
        ),
        (
            "SELECT '#1'::ord64 <-> 1",
            "ERROR 42883: operator does not exist: ord64 <-> i32",
        ),
        (
            "SELECT 2 ^ 3",
            "ERROR 42883: operator does not exist: i32 ^ i32",
        ),
        ("SELECT @ 1", "ERROR 42883: operator does not exist: @ i32"),
        (
            "SELECT <-> '#1'::ord64",
            "ERROR 42883: operator does not exist: <-> ord64",
        ),
        (
            "SELECT || 'x'",
            "ERROR 42883: operator does not exist: || text",
        ),
        (
            "SELECT ~ 'x'::text",
            "ERROR 42883: operator does not exist: ~ text",
        ),
        (
            "SELECT 1 */ 2",
            "ERROR 42883: operator does not exist: i32 */ i32",
        ),
        ("SELECT ^ 1", "ERROR 42601: expected an expression"),
        (long.as_str(), long_want.as_str()),
    ] {
        assert_eq!(run(&db, sql), want, "{sql}");
    }
    for (sym, want) in [
        ("a", "ERROR 42601: \"a\" is not an operator"),
        ("=>", "ERROR 42601: \"=>\" is not an operator"),
        ("=", "ERROR 0A000: operator = cannot be overloaded"),
        (
            "~",
            "ERROR 42P13: the infix ~ predicate must return boolean",
        ),
        (
            "~~",
            "ERROR 42P13: the infix ~~ predicate must return boolean",
        ),
    ] {
        let got = match jed::hostext::layouts::register(Environment::builder()).and_then(|b| {
            b.register_operator(jed::HostOperator::new(
                sym,
                "ord_distance",
                "ord64",
                "ord64",
            ))
        }) {
            Ok(_) => String::new(),
            Err(e) => format!("ERROR {}: {}", e.code(), e.message),
        };
        assert_eq!(got, want, "register_operator({sym})");
    }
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
            Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                Ok(Value::Text(
                    String::from_utf8_lossy(a[0].host_body().unwrap_or_default()).into_owned(),
                ))
            }),
        ),
        HostFunction::new(
            "blob_id",
            vec!["blob"],
            "blob",
            Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| Ok(a[0].clone())),
        ),
        HostFunction::new(
            "blob_has",
            vec!["blob", "blob"],
            "bool",
            Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| Ok(Value::Bool(true))),
        ),
        HostFunction::new(
            "blob_bad",
            vec!["blob"],
            "blob",
            Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| {
                Ok(Value::Text("x".to_string()))
            }),
        ),
        HostFunction::new(
            "bytea_cat",
            vec!["bytea", "bytea"],
            "bytea",
            Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| Ok(a[0].clone())),
        ),
        HostFunction::new(
            "bytea_has",
            vec!["bytea", "bytea"],
            "bool",
            Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| Ok(Value::Bool(true))),
        ),
        HostFunction::new(
            "i32_add",
            vec!["i32", "i32"],
            "i32",
            Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| Ok(a[0].clone())),
        ),
        HostFunction::new(
            "text_cat",
            vec!["text", "text"],
            "text",
            Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| Ok(a[0].clone())),
        ),
    ];
    for f in functions {
        b = b.register_function(f).unwrap();
    }

    for (src, dst, func, want) in [
        ("nope", "text", "blob_text", "42704"),
        // A cast between two built-in types is refused, before its function is looked up: the
        // registering component owns neither type (builtin-registration.md D1).
        ("i32", "text", "blob_text", "42501"),
        ("blob", "blob", "blob_id", "42P17"),
        ("blob", "text", "missing", "42883"),
        ("blob", "text", "blob_text", ""),
        ("blob", "text", "blob_text", "42710"),
    ] {
        let r = b
            .clone()
            .register_cast(HostCast::new(src, dst, func, CastContext::Explicit));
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
        // A symbol must lex as exactly one operator token (grammar.md §4).
        ("", "blob_has", "blob", "blob", "42601"),
        ("a", "blob_has", "blob", "blob", "42601"),
        (" <->", "blob_has", "blob", "blob", "42601"),
        ("<->-", "blob_has", "blob", "blob", "42601"),
        ("=>", "blob_has", "blob", "blob", "42601"),
        ("--", "blob_has", "blob", "blob", "42601"),
        ("/*", "blob_has", "blob", "blob", "42601"),
        (&"@".repeat(64), "blob_has", "blob", "blob", "42601"),
        // D8 allows infix ~ and ~~ only on a signature with a host type.
        ("=", "blob_has", "blob", "blob", "0A000"),
        ("!=", "blob_has", "blob", "blob", "0A000"),
        ("~", "blob_has", "blob", "blob", ""),
        ("~", "text_cat", "text", "text", "0A000"),
        ("!~*", "blob_has", "blob", "blob", "0A000"),
        ("~~", "blob_has", "blob", "blob", ""),
        ("~~", "bytea_has", "bytea", "bytea", "0A000"),
        // A generic operator: any other symbol (D11).
        ("&", "blob_has", "blob", "blob", ""),
        ("<->", "blob_has", "blob", "blob", ""),
        ("@-", "blob_has", "blob", "blob", ""),
        (&"@".repeat(63), "blob_has", "blob", "blob", ""),
        // `^` is ranked on its own rung but has no built-in meaning.
        ("^", "blob_has", "blob", "blob", ""),
        ("<->", "blob_has", "blob", "blob", "42723"),
        ("@>", "blob_has", "blob", "nope", "42704"),
        ("@>", "missing", "blob", "blob", "42883"),
        ("@>", "blob_has", "blob", "blob", ""),
        ("@>", "blob_has", "blob", "blob", "42723"),
        // A pair a built-in operator already accepts (extensibility.md §4.2.2), a preloaded type's
        // included; a symbol the built-ins do not define over the pair is free.
        ("||", "bytea_cat", "bytea", "bytea", "42723"),
        ("||", "text_cat", "text", "text", "42723"),
        ("+", "i32_add", "i32", "i32", "42723"),
        ("@>", "bytea_has", "bytea", "bytea", ""),
    ] {
        let res = b
            .clone()
            .register_operator(jed::HostOperator::new(sym, func, l, r));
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
        predicate_bounds: Vec::new(),
        ordering: Vec::new(),
        component_id: String::new(),
        version: 0,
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
        canonical_union: false,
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
    // Parameters: a host value of the type, or text through the input; another type is the store
    // mismatch 42804 (layout-classes.md §13.1).
    let insert = "INSERT INTO t VALUES ((SELECT count(*) FROM t)::i32 + 1, $1)";
    for (arg, want) in [
        (Value::host("blob", b"a".to_vec()), ""),
        (Value::Text("b".to_string()), ""),
        (Value::Text("!b".to_string()), "22P02"),
        (Value::host("other", b"c".to_vec()), "42804"),
    ] {
        assert_eq!(
            exec_state(&db, insert, std::slice::from_ref(&arg)),
            want,
            "bind {arg:?}"
        );
    }
    // A kernel result of another type is 22000 (the checked-result rule).
    assert_eq!(exec_state(&db, "SELECT blob_bad(v) FROM t", &[]), "22000");
    // A table in an attached database may use a host type (layout-classes.md §13.8 item 8): each
    // file resolves its own type directory against the handle's one registry.
    db.attach("aux", AttachSource::memory(), false).unwrap();
    for sql in [
        "CREATE TABLE aux.t (v blob)",
        "CREATE TABLE aux.u (v blob[])",
        "CREATE TABLE aux.w (id i32)",
        "ALTER TABLE aux.w ADD COLUMN v blob",
    ] {
        assert_eq!(exec_state(&db, sql, &[]), "", "{sql}");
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

/// A host-typed column on a file-backed attachment's table persists in that file's own type
/// directory (layout-classes.md §13.8 item 8, attached-databases.md §8): it reads back through the
/// attachment and standalone, and the type's availability is decided per file — the attachment of
/// the file to a handle without the type, or with another version, opens, and its host-typed columns
/// are XX002. A composite, enum or domain column there stays 0A000. Mirrors impl/go
/// TestHostTypeOnAttachedFile.
#[test]
fn host_type_on_attached_file() {
    let aux_path = tmp("attached_aux.jed");
    let env = |v: u32| -> Environment {
        let b = Environment::builder();
        if v == 0 {
            return b.build();
        }
        b.register_type(blob_type(v)).unwrap().build()
    };
    Database::create(&aux_path, CreateOptions::default())
        .unwrap()
        .close()
        .unwrap();
    let attached = |v: u32| -> Database {
        let db = Database::create_memory(MemoryOptions {
            environment: env(v),
            ..Default::default()
        })
        .unwrap();
        db.attach("aux", AttachSource::file(&aux_path), false)
            .unwrap_or_else(|e| panic!("attach: {}", e.message));
        db
    };

    let db = attached(1);
    for sql in [
        "CREATE TABLE aux.t (id i32 PRIMARY KEY, v blob, vs blob[], n varchar(4))",
        "INSERT INTO aux.t VALUES (1, 'one', '{a,b}', 'x'), (2, NULL, NULL, NULL)",
        "CREATE INDEX t_v ON aux.t (v)",
        "CREATE TYPE pr AS (a i32)",
        "CREATE TYPE mood AS ENUM ('a')",
        "CREATE DOMAIN dm AS blob",
    ] {
        assert_eq!(run(&db, sql), "", "{sql}");
    }
    for sql in [
        "CREATE TABLE aux.c (p pr)",
        "CREATE TABLE aux.e (m mood)",
        "CREATE TABLE aux.d (d dm)",
    ] {
        assert_eq!(exec_state(&db, sql, &[]), "0A000", "{sql}");
    }
    assert_eq!(
        run(&db, "SELECT id, v, vs, n FROM aux.t ORDER BY id"),
        "1|one|{a,b}|x; 2|NULL|NULL|NULL"
    );
    db.detach("aux").unwrap();
    db.close().unwrap();

    // Standalone, with the type registered: the rows and the column types read back.
    let alone = open(&aux_path, env(1));
    assert_eq!(
        run(
            &alone,
            "SELECT name, type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal"
        ),
        "id|i32; v|blob; vs|blob[]; n|varchar(4)"
    );
    assert_eq!(run(&alone, "SELECT id FROM t WHERE v = 'one'"), "1");
    alone.close().unwrap();

    // Attached to a handle without the type, or with another version: the attachment opens, its
    // blob columns are XX002, and the others read.
    for v in [0, 2] {
        let db = attached(v);
        for sql in ["SELECT v FROM aux.t", "SELECT vs FROM aux.t"] {
            assert_eq!(exec_state(&db, sql, &[]), "XX002", "version {v}: {sql}");
        }
        assert_eq!(
            run(&db, "SELECT id, n FROM aux.t ORDER BY id"),
            "1|x; 2|NULL",
            "version {v}"
        );
        db.detach("aux").unwrap();
        db.close().unwrap();
    }
    let _ = std::fs::remove_file(&aux_path);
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

/// `num` is a toy integer-class host type: its text is the decimal integer.
fn num_type(name: &str, class: HostIntClass) -> HostType {
    HostType::new_int(
        name,
        &format!("test/{name}"),
        class,
        |s: &str| {
            s.parse::<i64>()
                .map_err(|_| EngineError::new(SqlState::InvalidTextRepresentation, "bad num"))
        },
        |v: i64| v.to_string(),
    )
}

/// A file reopened with the same identity but another layout class is XX002 for the column, naming
/// both layouts (host-types.md §9); the file still opens.
#[test]
fn host_type_layout_mismatch() {
    let path = tmp("layout.jed");
    let env = |class: HostIntClass| -> Environment {
        Environment::builder()
            .register_type(num_type("num", class))
            .unwrap()
            .build()
    };
    let db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                environment: env(HostIntClass::Int32),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    for sql in [
        "CREATE TABLE t (id i32 PRIMARY KEY, v num)",
        "INSERT INTO t VALUES (1, '7')",
    ] {
        assert_eq!(run(&db, sql), "", "{sql}");
    }
    db.close().unwrap();
    let db = open(&path, env(HostIntClass::Int64));
    let got = run(&db, "SELECT v FROM t");
    assert!(
        got.starts_with("ERROR XX002: ")
            && got.contains("written with layout int32, but layout int64 is registered"),
        "got {got}"
    );
    // The table's other columns stay readable.
    assert_eq!(run(&db, "SELECT id FROM t"), "1");
    db.close().unwrap();
    let _ = std::fs::remove_file(&path);
}

/// The class-specific registration errors and value checks (host-types.md §2.1, §7).
#[test]
fn host_type_class_registration() {
    for n in [0, 256] {
        let ty = HostType::new_bytes(
            "w",
            "test/w",
            n,
            |s: &str| Ok(s.as_bytes().to_vec()),
            |b: &[u8]| String::from_utf8_lossy(b).into_owned(),
        );
        assert_eq!(
            state_of(Environment::builder().register_type(ty)),
            "22023",
            "bytes({n})"
        );
    }
    // An integer-class type may register a GiST opclass, whose routines see its key bytes
    // (builtin-registration.md §7 step 7c).
    let b = Environment::builder()
        .register_type(num_type("num", HostIntClass::Int16))
        .unwrap();
    let op = HostGistOpclass {
        predicate_bounds: Vec::new(),
        ordering: Vec::new(),
        component_id: String::new(),
        version: 0,
        name: "num_ops".to_string(),
        operators: Vec::new(),
        leaf_key: Some(Arc::new(|b: &[u8]| b.to_vec())),
        union: Some(Arc::new(|a: &[u8], _: &[u8]| a.to_vec())),
        canonical_union: false,
        consistent: Some(Arc::new(|_: &[u8], _: &str, _: &Value| true)),
    };
    if let Err(e) = b.clone().register_gist_opclass("num", op) {
        panic!("register_gist_opclass on int16: {}", e.message);
    }
    // Values the class cannot hold.
    let ty = num_type("n16", HostIntClass::Int16);
    let h = ty.handle();
    let db = Database::create_memory(MemoryOptions {
        environment: b.register_type(ty).unwrap().build(),
        page_size: 256,
        ..Default::default()
    })
    .unwrap();
    assert_eq!(run(&db, "CREATE TABLE t (v n16)"), "");
    for (v, want) in [
        (h.int_value(40000), "22003"),
        (Value::host("n16", vec![1, 2]), "22000"),
    ] {
        assert_eq!(
            exec_state(&db, "INSERT INTO t VALUES ($1)", std::slice::from_ref(&v)),
            want,
            "bind {v:?}"
        );
    }
    assert_eq!(
        exec_state(&db, "INSERT INTO t VALUES ($1)", &[h.int_value(-32768)]),
        ""
    );
    let mut s = db.session(SessionOptions::default());
    let rows = match s.query_outcome("SELECT v FROM t", &[]).unwrap() {
        Outcome::Query { rows, .. } => rows,
        Outcome::Statement { .. } => panic!("expected rows"),
    };
    assert_eq!(rows.len(), 1);
    assert_eq!(rows[0][0].as_host_int(), Some(-32768));
    assert_eq!(rows[0][0].host_body(), None);
}

/// The integer host form adds no size (spec/design/host-types.md §2.1): a host value stays the
/// type handle plus one body slot, which holds either the byte body or the `i64` (the `Vec`'s
/// capacity niche tags the two), so `Value` keeps its size.
#[test]
fn host_int_value_does_not_grow_value() {
    assert_eq!(
        std::mem::size_of::<jed::host_type::HostValue>(),
        std::mem::size_of::<(Arc<()>, Vec<u8>)>()
    );
    assert_eq!(std::mem::size_of::<Value>(), VALUE_SIZE);
}

/// `size_of::<Value>()` before host integer classes landed (64-bit targets).
#[cfg(target_pointer_width = "64")]
const VALUE_SIZE: usize = 72;
#[cfg(not(target_pointer_width = "64"))]
const VALUE_SIZE: usize = std::mem::size_of::<Value>();

/// A `bytes(n)` type wider than any built-in fixed slot (n = 20, and the widest, 255) as an elided
/// primary key whose leaves share a key prefix the key straddles, beside a nullable column of the
/// same type, through a file that is reopened (lazy leaves) and rewritten. Mirrors impl/go
/// TestHostBytesWideKey.
#[test]
fn host_bytes_wide_key() {
    for n in [20, 255] {
        host_bytes_wide_key_at(n);
    }
}

fn host_bytes_wide_key_at(n: usize) {
    let name = format!("w{n}");
    let ty = || {
        HostType::new_bytes(
            &name,
            &format!("test/{name}"),
            n,
            move |s: &str| {
                if s.len() != n {
                    return Err(EngineError::new(
                        SqlState::InvalidTextRepresentation,
                        "wrong width",
                    ));
                }
                Ok(s.as_bytes().to_vec())
            },
            |b: &[u8]| String::from_utf8_lossy(b).into_owned(),
        )
    };
    let env = || Environment::builder().register_type(ty()).unwrap().build();
    // Keys share all but their last 8 bytes, so a leaf's shared prefix ends inside the key.
    let key = |i: usize| format!("sharedprefix{}{i:08}", "_".repeat(n - 20));
    let value = |i: usize| format!("value-{i:0w$}", w = n - 6);
    let path = tmp(&format!("wide_key_{n}.jed"));
    let db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                environment: env(),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    assert_eq!(
        run(
            &db,
            &format!("CREATE TABLE t (k {name} PRIMARY KEY, v {name}, n i32)")
        ),
        ""
    );
    for i in 0..300 {
        let v = if i % 3 == 0 {
            "NULL".to_string()
        } else {
            format!("'{}'", value(i))
        };
        let sql = format!("INSERT INTO t VALUES ('{}', {v}, {i})", key(i));
        assert_eq!(run(&db, &sql), "", "{sql}");
    }
    db.close().unwrap();
    let db = open(&path, env());
    assert_eq!(
        run(
            &db,
            &format!("SELECT k, v, n FROM t WHERE k = '{}'", key(7))
        ),
        format!("{}|{}|7", key(7), value(7)),
        "bytes({n})"
    );
    assert_eq!(
        run(&db, "SELECT count(*), count(v), min(k), max(v) FROM t"),
        format!("300|200|{}|{}", key(0), value(299)),
        "bytes({n})"
    );
    // Rewrite rows in place (the leaf re-encodes records it holds lazily).
    assert_eq!(run(&db, "UPDATE t SET n = n + 1 WHERE n % 5 = 0"), "");
    assert_eq!(
        run(&db, "SELECT count(*) FROM t WHERE v IS NULL AND n % 5 = 1"),
        "40",
        "bytes({n})"
    );
    db.close().unwrap();
    let _ = std::fs::remove_file(&path);
}

/// The custom-key and not-comparable registration errors, and a reopen under a registration of a
/// different kind (host-types.md §2.3, §9): the recorded kind is part of the layout, so a mismatch
/// makes the type unavailable while the table's other columns stay readable. Mirrors Go's
/// TestHostTypeKeyKinds.
#[test]
fn host_type_key_kinds() {
    let input = |s: &str| -> jed::Result<Vec<u8>> { Ok(s.as_bytes().to_vec()) };
    let output = |b: &[u8]| String::from_utf8_lossy(b).into_owned();
    let lower = |b: &[u8]| b.to_ascii_lowercase();
    for (ty, want) in [
        (
            HostType::new("k", "test/k", input, output)
                .with_key(lower)
                .not_comparable(),
            "a custom key and not comparable cannot be combined",
        ),
        (
            HostType::new_bytes("k", "test/k", 4, input, output).with_key(lower),
            "needs layout class varbytes",
        ),
        (
            num_type("k", HostIntClass::Int32).not_comparable(),
            "needs layout class varbytes",
        ),
    ] {
        match Environment::builder().register_type(ty) {
            Err(e) => assert!(
                e.code() == "22023" && e.message.contains(want),
                "got {} {}, want 22023 {want}",
                e.code(),
                e.message
            ),
            Ok(_) => panic!("registered; want 22023 {want}"),
        }
    }

    let path = tmp("key_kinds.jed");
    let env =
        |ty: HostType| -> Environment { Environment::builder().register_type(ty).unwrap().build() };
    let keyed = || HostType::new("ci", "test/ci", input, output).with_key(lower);
    let db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                environment: env(keyed()),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    for sql in [
        "CREATE TABLE t (id i32 PRIMARY KEY, v ci)",
        "INSERT INTO t VALUES (1, 'A'), (2, 'b')",
    ] {
        assert_eq!(run(&db, sql), "", "{sql}");
    }
    db.close().unwrap();
    for (ty, want) in [
        (
            HostType::new("ci", "test/ci", input, output),
            "written with layout varbytes with a custom key, but layout varbytes is registered",
        ),
        (
            HostType::new("ci", "test/ci", input, output).not_comparable(),
            "written with layout varbytes with a custom key, but layout varbytes, not comparable is registered",
        ),
    ] {
        let db = open(&path, env(ty));
        let got = run(&db, "SELECT v FROM t");
        assert!(
            got.starts_with("ERROR XX002: ") && got.contains(want),
            "got {got}, want XX002 {want}"
        );
        assert_eq!(run(&db, "SELECT id FROM t ORDER BY id"), "1; 2");
        db.close().unwrap();
    }
    // The matching registration reads the key's order back.
    let db = open(&path, env(keyed()));
    assert_eq!(run(&db, "SELECT id FROM t WHERE v = 'a'"), "1");
    db.close().unwrap();
    let _ = std::fs::remove_file(&path);
}

/// A type's category registration (host-types.md §2.4) and a host argument in a built-in function's
/// slot (§5.2): it fits through the one registered implicit cast into a member type of the slot's
/// family, and casts reaching two member types admit neither. Mirrors Go's TestHostTypeCategory.
#[test]
fn host_type_category() {
    let input = |s: &str| -> jed::Result<Vec<u8>> { Ok(s.as_bytes().to_vec()) };
    let output = |b: &[u8]| String::from_utf8_lossy(b).into_owned();
    for c in ['\0', '\u{1F}', '\u{7F}', '\u{80}', 'é'] {
        match Environment::builder()
            .register_type(HostType::new("k", "test/k", input, output).with_category(c))
        {
            Err(e) => assert!(
                e.code() == "22023" && e.message.contains("category"),
                "category {c:?}: got {} {}, want 22023",
                e.code(),
                e.message
            ),
            Ok(_) => panic!("category {c:?}: registered, want 22023"),
        }
    }
    for c in [' ', 'N', '~'] {
        if let Err(e) = Environment::builder().register_type(
            HostType::new("k", "test/k", input, output)
                .with_category(c)
                .preferred(),
        ) {
            panic!("category {c:?}: {}", e.message);
        }
    }

    // one casts implicitly to i64 only; two to i32 and i64. repeat's integer family slot admits
    // neither of two's casts (42883); abs is registered per integer type, as PostgreSQL's abs(int2),
    // abs(int4) and abs(int8) are, so two reaches abs(i32) and abs(i64) at one cost: 42725
    // (arg-coercion.md §4).
    let mut b = Environment::builder();
    for name in ["one", "two", "other"] {
        b = b
            .register_type(HostType::new(name, format!("test/{name}"), input, output))
            .unwrap();
    }
    for (name, arg, result) in [
        ("one_i64", "one", "i64"),
        ("two_i32", "two", "i32"),
        ("two_i64", "two", "i64"),
        ("abs", "other", "i64"),
    ] {
        let f = HostFunction::new(
            name,
            vec![arg],
            result,
            Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                let s = String::from_utf8_lossy(a[0].host_body().unwrap_or_default()).into_owned();
                s.parse::<i64>().map(Value::Int).map_err(|_| {
                    EngineError::new(SqlState::InvalidTextRepresentation, "not an integer")
                })
            }),
        );
        b = b.register_function(f).unwrap();
    }
    for (source, target, func) in [
        ("one", "i64", "one_i64"),
        ("two", "i32", "two_i32"),
        ("two", "i64", "two_i64"),
    ] {
        b = b
            .register_cast(HostCast::new(source, target, func, CastContext::Implicit))
            .unwrap();
    }
    let db = Database::create_memory(MemoryOptions {
        environment: b.build(),
        ..Default::default()
    })
    .unwrap();
    for sql in [
        "CREATE TABLE t (a one, b two)",
        "INSERT INTO t VALUES ('3', '3')",
    ] {
        assert_eq!(run(&db, sql), "", "{sql}");
    }
    for (sql, want) in [
        // repeat's resolution, and abs's argument-coercion pass beside the host abs(other).
        ("SELECT repeat('x', a), abs(a) FROM t", "xxx|3"),
        ("SELECT repeat('x', b) FROM t", "42883"),
        ("SELECT abs(b) FROM t", "42725"),
    ] {
        let got = run(&db, sql);
        let got = match got.strip_prefix("ERROR ") {
            Some(rest) => rest[..5].to_string(),
            None => got,
        };
        assert_eq!(got, want, "{sql}");
    }
}

/// `lim` is a toy varbytes type taking varchar(n)'s typmod (host-types.md §2.5): one modifier n in
/// 1 … 100, a value of more than n bytes cut to n by an explicit cast and refused (22001) by a store.
/// typmod_in returns -1 for 99, to reach the engine's negative-typmod error.
fn lim_type(with_typmod: bool) -> HostType {
    let ty = HostType::new(
        "lim",
        "test/lim",
        |s: &str| Ok(s.as_bytes().to_vec()),
        |b: &[u8]| String::from_utf8_lossy(b).into_owned(),
    );
    if !with_typmod {
        return ty;
    }
    ty.with_typmod(
        |mods: &[i64]| match mods {
            [99] => Ok(-1),
            [m] if (1..=100).contains(m) => Ok(*m as i32),
            _ => Err(EngineError::new(SqlState::InvalidParameterValue, "bad lim")),
        },
        |tm: i32| format!("({tm})"),
        |body: &[u8], tm: i32, explicit: bool| {
            let n = tm as usize;
            if body.len() <= n {
                return Ok(body.to_vec());
            }
            if !explicit {
                return Err(EngineError::new(
                    SqlState::StringDataRightTruncation,
                    "too long for lim",
                ));
            }
            Ok(body[..n].to_vec())
        },
    )
}

/// What the corpus cannot reach of a host typmod (host-types.md §2.5, §8, §9): the registration
/// errors, typmod_in's error mapping, the descriptor's typmod surviving a reopen, and a use recorded
/// with a typmod reopened under a registration without one. Mirrors Go's TestHostTypeTypmod (Rust's
/// typmod_in errors are always jed errors, so Go's plain-error case has no counterpart).
#[test]
fn host_type_typmod() {
    let input = |s: &str| -> jed::Result<Vec<u8>> { Ok(s.as_bytes().to_vec()) };
    let output = |b: &[u8]| String::from_utf8_lossy(b).into_owned();
    let int_input = |s: &str| -> jed::Result<i64> {
        s.parse::<i64>()
            .map_err(|_| EngineError::new(SqlState::InvalidTextRepresentation, "bad"))
    };
    let int_output = |v: i64| v.to_string();
    let tm_in = |_: &[i64]| -> jed::Result<i32> { Ok(1) };
    let tm_out = |_: i32| "(1)".to_string();
    let apply = |b: &[u8], _: i32, _: bool| -> jed::Result<Vec<u8>> { Ok(b.to_vec()) };
    let int_apply = |v: i64, _: i32, _: bool| -> jed::Result<i64> { Ok(v) };
    for (ty, want) in [
        (
            HostType::new_int("m", "test/m", HostIntClass::Int32, int_input, int_output)
                .with_typmod(tm_in, tm_out, apply),
            "with_int_typmod",
        ),
        (
            HostType::new("m", "test/m", input, output).with_int_typmod(tm_in, tm_out, int_apply),
            "with_typmod",
        ),
        (
            HostType::new_bytes("m", "test/m", 4, input, output)
                .with_int_typmod(tm_in, tm_out, int_apply),
            "with_typmod",
        ),
    ] {
        match Environment::builder().register_type(ty) {
            Err(e) => assert!(
                e.code() == "22023" && e.message.contains(want),
                "got {} {}, want 22023 {want:?}",
                e.code(),
                e.message
            ),
            Ok(_) => panic!("registered, want 22023 {want:?}"),
        }
    }
    // Both apply forms register on their own class.
    for ty in [
        HostType::new_int("m", "test/m", HostIntClass::Int16, int_input, int_output)
            .with_int_typmod(tm_in, tm_out, int_apply),
        HostType::new_bytes("m", "test/m", 4, input, output).with_typmod(tm_in, tm_out, apply),
    ] {
        if let Err(e) = Environment::builder().register_type(ty) {
            panic!("register: {}", e.message);
        }
    }

    let path = tmp("typmod.jed");
    let env = |with: bool| -> Environment {
        Environment::builder()
            .register_type(lim_type(with))
            .unwrap()
            .build()
    };
    let db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                environment: env(true),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    // typmod_in's errors: its own as is, a negative typmod 22023.
    for (sql, want) in [
        ("SELECT 'x'::lim(101)", "ERROR 22023: bad lim"),
        ("SELECT 'x'::lim(0)", "ERROR 22023: bad lim"),
        (
            "CREATE TABLE z (v lim(99))",
            "ERROR 22023: typmod_in for type lim returned a negative typmod",
        ),
    ] {
        assert_eq!(run(&db, sql), want, "{sql}");
    }
    for sql in [
        "CREATE TYPE pr AS (x lim(2))",
        "CREATE DOMAIN dl AS lim(2)",
        "CREATE TABLE t (id i32 PRIMARY KEY, v lim(3), vs lim(2)[], p pr, d dl, w lim)",
        "INSERT INTO t VALUES (1, 'abc', '{ab}', ROW('xy'), 'de', 'unbounded')",
    ] {
        assert_eq!(run(&db, sql), "", "{sql}");
    }
    db.close().unwrap();

    // The same registration reads every typmod back from the descriptors and still applies it.
    let db = open(&path, env(true));
    assert_eq!(
        run(
            &db,
            "SELECT name, type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal"
        ),
        "id|i32; v|lim(3); vs|lim(2)[]; p|pr; d|dl; w|lim"
    );
    assert_eq!(
        run(&db, "SELECT name, type FROM jed_type_fields"),
        "x|lim(2)"
    );
    for sql in [
        "INSERT INTO t (id, v) VALUES (2, 'abcd')",
        "INSERT INTO t (id, vs) VALUES (2, '{abc}')",
        "INSERT INTO t (id, p) VALUES (2, ROW('abc'))",
        "INSERT INTO t (id, d) VALUES (2, 'abc')",
    ] {
        assert_eq!(exec_state(&db, sql, &[]), "22001", "{sql}");
    }
    db.close().unwrap();

    // A registration without the typmod: the file's directory entry for lim is unavailable, so every
    // use of it is (XX002) — the column of the same type without a typmod too (layout-classes.md
    // §13.8 item 7: availability is per directory entry).
    let db = open(&path, env(false));
    for sql in [
        "SELECT v FROM t",
        "SELECT vs FROM t",
        "SELECT * FROM t",
        "SELECT w FROM t",
    ] {
        let got = run(&db, sql);
        assert!(
            got.starts_with("ERROR XX002: ")
                && got.contains(
                    r#"type "lim" is not available: the database was written with a type modifier, but the registered type takes none"#
                ),
            "{sql}: got {got}"
        );
    }
    // The table's other columns stay readable.
    assert_eq!(run(&db, "SELECT id FROM t"), "1");
    db.close().unwrap();
    let _ = std::fs::remove_file(&path);
}

/// bytea is the preloaded type of class varbytes (layout-classes.md §13.7): its name is a built-in
/// name, a value is never a host value at the API (`Value::Bytea`, no host type name), a host
/// function over it resolves (a bare literal read by byteain), and a host varbytes type stays an
/// island beside it. Mirrors impl/go TestByteaIsAPreloadedType.
#[test]
fn bytea_is_a_preloaded_type() {
    let input = |s: &str| -> jed::Result<Vec<u8>> { Ok(s.as_bytes().to_vec()) };
    let output = |b: &[u8]| String::from_utf8_lossy(b).into_owned();
    let b = Environment::builder();
    assert_eq!(
        state_of(
            b.clone()
                .register_type(HostType::new("bytea", "test/bytea", input, output))
        ),
        "42710",
        "register_type(bytea)"
    );
    let mut b = b.register_type(blob_type(0)).unwrap();
    for f in [
        HostFunction::new(
            "bytea_echo",
            vec!["bytea"],
            "bytea",
            Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| Ok(a[0].clone())),
        ),
        HostFunction::new(
            "bytea_uuid",
            vec!["bytea"],
            "uuid",
            Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| Ok(Value::Uuid([0; 16]))),
        ),
    ] {
        b = b.register_function(f).unwrap();
    }
    // A host operator over a preloaded type registers and resolves where no built-in one does.
    for ty in ["bytea", "uuid"] {
        let f = HostFunction::new(
            &format!("{ty}_op"),
            vec![ty, ty],
            "bool",
            Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| Ok(Value::Bool(true))),
        );
        b = b.register_function(f).unwrap();
        b = b
            .register_operator(jed::HostOperator::new("+", format!("{ty}_op"), ty, ty))
            .unwrap_or_else(|e| panic!("register_operator(+, {ty}, {ty}) = {e:?}"));
    }
    // A cast between bytea and uuid is between two built-in types, which no host owns
    // (builtin-registration.md D1): 42501, whether or not the pair has one.
    assert_eq!(
        state_of(b.clone().register_cast(HostCast::new(
            "bytea",
            "uuid",
            "bytea_uuid",
            CastContext::Explicit
        ))),
        "42501",
        "register_cast(bytea, uuid)"
    );
    let db = Database::create_memory(MemoryOptions {
        environment: b.build(),
        ..Default::default()
    })
    .unwrap();
    assert_eq!(
        run(&db, "CREATE TABLE t (id i32 PRIMARY KEY, b bytea, x blob)"),
        ""
    );
    assert_eq!(run(&db, r"INSERT INTO t VALUES (1, '\x00ff', 'a')"), "");
    let one = |sql: &str, params: &[Value]| -> Value {
        let mut s = db.session(SessionOptions::default());
        match s.query_outcome(sql, params) {
            Ok(Outcome::Query { mut rows, .. }) => rows.remove(0).remove(0),
            other => panic!("{sql}: {other:?}"),
        }
    };
    let v = one(r"SELECT bytea_echo('\x0102')", &[]);
    assert_eq!(v, Value::Bytea(vec![1, 2]), "bytea_echo literal");
    assert_eq!(v.render(), r"\x0102");
    assert_eq!(v.host_type_name(), None);
    assert_eq!(v.host_body(), None);
    assert_eq!(
        one("SELECT bytea_echo(b) FROM t", &[]),
        Value::Bytea(vec![0, 0xff])
    );
    assert_eq!(
        one("SELECT bytea_echo($1)", &[Value::Bytea(vec![7])]),
        Value::Bytea(vec![7])
    );
    assert_eq!(one("SELECT b FROM t", &[]), Value::Bytea(vec![0, 0xff]));
    assert_eq!(
        one("SELECT b + b FROM t", &[]),
        Value::Bool(true),
        "the host operator"
    );
    assert_eq!(
        one(r"SELECT b < '\x01'::bytea FROM t", &[]),
        Value::Bool(true),
        "the built-in <"
    );
    assert_eq!(exec_state(&db, "SELECT b = x FROM t", &[]), "42883");
    assert_eq!(exec_state(&db, "SELECT x = b FROM t", &[]), "42883");
    // DDL over the name answers as over any built-in type name (here i32).
    for ddl in [
        "DROP TYPE {}",
        "ALTER TYPE {} ADD VALUE 'x'",
        "ALTER TYPE {} RENAME TO z",
    ] {
        let got = exec_state(&db, &ddl.replace("{}", "bytea"), &[]);
        let want = exec_state(&db, &ddl.replace("{}", "i32"), &[]);
        assert_eq!(
            got, want,
            "{ddl}: bytea answers {got:?}, i32 answers {want:?}"
        );
    }
}

/// i16, i32 and i64 are the preloaded types of classes int16, int32 and int64 (layout-classes.md
/// §13.7 7b): their names (aliases included) are built-in names, their values stay inline and are
/// never host values, a host function over one resolves, and a host integer-class type stays an
/// island beside them. The entries themselves are src/host_type.rs `integers_are_preloaded_entries`.
/// Mirrors impl/go TestIntegersArePreloadedTypes.
#[test]
fn integers_are_preloaded_types() {
    let b = Environment::builder();
    for name in [
        "i16", "i32", "i64", "int", "integer", "bigint", "smallint", "int2", "int4", "int8",
    ] {
        assert_eq!(
            state_of(b.clone().register_type(num_type(name, HostIntClass::Int64))),
            "42710",
            "register_type({name})"
        );
    }
    let mut b = b
        .register_type(num_type("n64", HostIntClass::Int64))
        .unwrap();
    for f in [
        HostFunction::new(
            "i64_twice",
            vec!["bigint"],
            "i64",
            Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| match a[0] {
                Value::Int(n) => Ok(Value::Int(2 * n)),
                ref v => panic!("i64_twice({v:?})"),
            }),
        ),
        HostFunction::new(
            "i32_to_i64",
            vec!["i32"],
            "i64",
            Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| Ok(a[0].clone())),
        ),
    ] {
        b = b.register_function(f).unwrap();
    }
    // A cast between two integers is between two built-in types, which no host owns
    // (builtin-registration.md D1): 42501, whether or not the pair has one.
    assert_eq!(
        state_of(b.clone().register_cast(HostCast::new(
            "i32",
            "i64",
            "i32_to_i64",
            CastContext::Explicit
        ))),
        "42501",
        "register_cast(i32, i64)"
    );
    let db = Database::create_memory(MemoryOptions {
        environment: b.build(),
        ..Default::default()
    })
    .unwrap();
    assert_eq!(
        run(
            &db,
            "CREATE TABLE t (id i32 PRIMARY KEY, i i64, n n64, d date)"
        ),
        ""
    );
    assert_eq!(
        run(&db, "INSERT INTO t VALUES (1, 41, '7', '2026-12-07')"),
        ""
    );
    let one = |sql: &str| -> Value {
        let mut s = db.session(SessionOptions::default());
        match s.query_outcome(sql, &[]) {
            Ok(Outcome::Query { mut rows, .. }) => rows.remove(0).remove(0),
            other => panic!("{sql}: {other:?}"),
        }
    };
    for sql in [
        "SELECT i64_twice(21)",
        "SELECT i64_twice(i - 20) FROM t",
        "SELECT i64_twice(id + 20) FROM t",
    ] {
        let v = one(sql);
        assert_eq!(v, Value::Int(42), "{sql}");
        assert_eq!(v.host_type_name(), None, "{sql}");
        assert_eq!(v.host_body(), None, "{sql}");
    }
    let v = one("SELECT i FROM t");
    assert_eq!(v, Value::Int(41));
    assert_eq!(v.host_type_name(), None);
    // An int64-class host type is not i64 (layout-classes.md §13.7 item 5).
    for sql in [
        "SELECT n = i FROM t",
        "SELECT i = n FROM t",
        "UPDATE t SET i = n",
        "UPDATE t SET n = i",
    ] {
        assert_eq!(exec_state(&db, sql, &[]), mismatch_code(sql), "{sql}");
    }
    // date, which shares int32 with i32, is still date (never its class's carrier).
    assert!(matches!(one("SELECT d FROM t"), Value::Date(_)));
    assert_eq!(one("SELECT n FROM t").host_type_name(), Some("n64"));
    // DDL over the names answers as over any built-in type name (here bool).
    for ddl in [
        "DROP TYPE {}",
        "ALTER TYPE {} ADD VALUE 'x'",
        "ALTER TYPE {} RENAME TO z",
        "CREATE TYPE {} AS ENUM ('a')",
    ] {
        let want = exec_state(&db, &ddl.replace("{}", "bool"), &[]);
        for name in ["i16", "i64", "bigint"] {
            let got = exec_state(&db, &ddl.replace("{}", name), &[]);
            assert_eq!(
                got, want,
                "{ddl}: {name} answers {got:?}, bool answers {want:?}"
            );
        }
    }
}

/// date, time, timestamp and timestamptz are the preloaded types of classes int32 and int64
/// (layout-classes.md §13.7 7c): their names (aliases included) are built-in names, their values
/// stay inline and are never host values, a host function over one resolves and receives the
/// inline value, and a type's identity is its own, never its class's carrier (date is not i32;
/// time, timestamp and timestamptz are not i64) nor a host type of its class. A reopen keeps the
/// typmods of timestamp(3) and timestamp(2)[]. The entries themselves are src/host_type.rs
/// `temporal_types_are_preloaded_entries`. Mirrors impl/go TestTemporalTypesArePreloadedTypes.
#[test]
fn temporal_types_are_preloaded_types() {
    let b = Environment::builder();
    for name in ["date", "time", "timestamp", "timestamptz"] {
        assert_eq!(
            state_of(b.clone().register_type(num_type(name, HostIntClass::Int64))),
            "42710",
            "register_type({name})"
        );
    }
    // An alias is not a host type name at all (42602 before the built-in check).
    for name in [
        "time without time zone",
        "timestamp without time zone",
        "timestamp with time zone",
    ] {
        assert_ne!(
            state_of(b.clone().register_type(num_type(name, HostIntClass::Int64))),
            "",
            "register_type({name:?})"
        );
    }
    let mut b = b
        .register_type(num_type("n64", HostIntClass::Int64))
        .unwrap()
        .register_type(num_type("n32", HostIntClass::Int32))
        .unwrap();
    let saw_tz = Arc::new(std::sync::Mutex::new(None::<Value>));
    let saw_date = Arc::new(std::sync::Mutex::new(None::<Value>));
    let (tz_seen, date_seen) = (saw_tz.clone(), saw_date.clone());
    for f in [
        HostFunction::new(
            "tz_next",
            vec!["timestamp with time zone"],
            "timestamptz",
            Box::new(move |_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                *tz_seen.lock().unwrap() = Some(a[0].clone());
                match a[0] {
                    Value::Timestamptz(n) => Ok(Value::Timestamptz(n + 1_000_000)),
                    ref v => panic!("tz_next({v:?})"),
                }
            }),
        ),
        HostFunction::new(
            "date_next",
            vec!["date"],
            "date",
            Box::new(move |_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                *date_seen.lock().unwrap() = Some(a[0].clone());
                match a[0] {
                    Value::Date(d) => Ok(Value::Date(d + 1)),
                    ref v => panic!("date_next({v:?})"),
                }
            }),
        ),
        HostFunction::new(
            "date_ts",
            vec!["date"],
            "timestamp",
            Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| match a[0] {
                Value::Date(d) => Ok(Value::Timestamp(i64::from(d) * 86_400_000_000)),
                ref v => panic!("date_ts({v:?})"),
            }),
        ),
    ] {
        b = b.register_function(f).unwrap();
    }
    // A cast between two temporal types is between two built-in types, which no host owns
    // (builtin-registration.md D1): 42501, whether or not the pair has one.
    assert_eq!(
        state_of(b.clone().register_cast(HostCast::new(
            "date",
            "timestamp",
            "date_ts",
            CastContext::Explicit
        ))),
        "42501",
        "register_cast(date, timestamp)"
    );
    let env = b.build();
    let path = tmp("temporal_preloaded.jed");
    let db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                environment: env.clone(),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    for sql in [
        "CREATE TABLE t (id i32 PRIMARY KEY, d date, ts timestamp(3), tz timestamptz, n64 n64, \
         n32 n32, tsa timestamp(2)[])",
        "INSERT INTO t VALUES (1, '2026-12-07', '2026-12-07 04:05:06.12345', \
         '2026-12-07 04:05:06+00', '7', '8', ARRAY['2026-12-07 04:05:06.129'::timestamp])",
    ] {
        assert_eq!(run(&db, sql), "", "{sql}");
    }
    db.close().unwrap();

    let db = open(&path, env);
    let one = |sql: &str| -> Value {
        let mut s = db.session(SessionOptions::default());
        match s.query_outcome(sql, &[]) {
            Ok(Outcome::Query { mut rows, .. }) => rows.remove(0).remove(0),
            other => panic!("{sql}: {other:?}"),
        }
    };
    for sql in [
        "SELECT date_next('2026-12-07')",
        "SELECT date_next(d) FROM t",
    ] {
        *saw_date.lock().unwrap() = None;
        let v = one(sql);
        assert!(matches!(v, Value::Date(_)), "{sql}: {v:?}");
        assert_eq!(v.render(), "2026-12-08", "{sql}");
        assert_eq!(v.host_type_name(), None, "{sql}");
        assert_eq!(v.host_body(), None, "{sql}");
        assert!(
            matches!(*saw_date.lock().unwrap(), Some(Value::Date(_))),
            "{sql}: the argument is an inline date"
        );
    }
    for sql in [
        "SELECT tz_next('2026-12-07 04:05:06+00')",
        "SELECT tz_next(tz) FROM t",
    ] {
        *saw_tz.lock().unwrap() = None;
        let v = one(sql);
        assert!(matches!(v, Value::Timestamptz(_)), "{sql}: {v:?}");
        assert_eq!(v.render(), "2026-12-07 04:05:07+00", "{sql}");
        assert_eq!(v.host_type_name(), None, "{sql}");
        assert!(
            matches!(*saw_tz.lock().unwrap(), Some(Value::Timestamptz(_))),
            "{sql}: the argument is an inline timestamptz"
        );
    }
    let v = one("SELECT ts FROM t");
    assert!(matches!(v, Value::Timestamp(_)), "{v:?}");
    assert_eq!(v.render(), "2026-12-07 04:05:06.123");
    assert_eq!(v.host_type_name(), None);
    let v = one("SELECT d FROM t");
    assert!(matches!(v, Value::Date(_)), "{v:?}");
    assert_eq!(v.as_host_int(), None, "a date value is not a host integer");
    assert!(matches!(one("SELECT tz FROM t"), Value::Timestamptz(_)));
    assert_eq!(
        run(&db, "SELECT tsa FROM t"),
        "{\"2026-12-07 04:05:06.13\"}"
    );
    assert_eq!(one("SELECT n64 FROM t").host_type_name(), Some("n64"));
    // An integer-class host type is not a temporal type of its class (layout-classes.md §13.7 7c
    // item 5).
    for sql in [
        "SELECT n64 = ts FROM t",
        "SELECT ts = n64 FROM t",
        "SELECT n64 = tz FROM t",
        "UPDATE t SET ts = n64",
        "UPDATE t SET n64 = ts",
        "SELECT n32 = d FROM t",
        "SELECT d = n32 FROM t",
        "UPDATE t SET d = n32",
        "UPDATE t SET n32 = d",
    ] {
        assert_eq!(exec_state(&db, sql, &[]), mismatch_code(sql), "{sql}");
    }
    // The column types after the reopen: each is its own type (date is never i32), and
    // timestamp(3) and timestamp(2)[] keep their typmods, which still apply.
    assert_eq!(
        run(
            &db,
            "SELECT type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal"
        ),
        "i32; date; timestamp(3); timestamptz; n64; n32; timestamp(2)[]"
    );
    {
        use jed::types::{ScalarType, Type};
        let t = db.table("t").expect("table t");
        // date has no scalar member: its catalog type is its entry (builtin-registration.md §3.6
        // item 5), never i32.
        let d = &t.columns[1].ty;
        assert!(d.is_date() && d.is_host() && !d.is_integer(), "column d");
        assert_ne!(*d, Type::Scalar(ScalarType::Int32), "column d");
        // So has timestamp: its catalog type is its entry, never i64.
        let ts = &t.columns[2].ty;
        assert!(
            ts.is_timestamp() && ts.is_host() && !ts.is_integer(),
            "column ts"
        );
        assert_ne!(*ts, Type::Scalar(ScalarType::Int64), "column ts");
        // And timestamptz.
        let tz = &t.columns[3].ty;
        assert!(
            tz.is_timestamptz() && tz.is_host() && !tz.is_integer(),
            "column tz"
        );
        assert_ne!(*tz, Type::Scalar(ScalarType::Int64), "column tz");
        assert_eq!(
            t.columns[2].temporal.map(|m| m.precision),
            Some(Some(3)),
            "column ts typmod"
        );
        assert!(
            matches!(&t.columns[6].ty, Type::Array(e) if e.is_timestamp()),
            "column tsa type"
        );
        assert_eq!(
            t.columns[6].temporal.map(|m| m.precision),
            Some(Some(2)),
            "column tsa typmod"
        );
    }
    assert_eq!(
        run(
            &db,
            "INSERT INTO t (id, ts, tsa) VALUES (2, '2026-12-07 04:05:06.98765', \
             ARRAY['2026-12-07 04:05:06.98765'::timestamp]) RETURNING ts, tsa"
        ),
        "2026-12-07 04:05:06.988|{\"2026-12-07 04:05:06.99\"}"
    );
    // DDL over the names answers as over any built-in type name (here bool).
    for ddl in [
        "DROP TYPE {}",
        "ALTER TYPE {} ADD VALUE 'x'",
        "ALTER TYPE {} RENAME TO z",
        "CREATE TYPE {} AS ENUM ('a')",
    ] {
        let want = exec_state(&db, &ddl.replace("{}", "bool"), &[]);
        for name in ["date", "time", "timestamp", "timestamptz"] {
            let got = exec_state(&db, &ddl.replace("{}", name), &[]);
            assert_eq!(
                got, want,
                "{ddl}: {name} answers {got:?}, bool answers {want:?}"
            );
        }
    }
    db.close().unwrap();
    let _ = std::fs::remove_file(&path);
}

/// A bool-class type's registration errors, value forms and parameter binding (host-types.md §2.1,
/// §3; layout-classes.md §13.7 7d), which the corpus cannot reach. Mirrors impl/go
/// TestHostTypeBoolClass.
#[test]
fn host_type_bool_class() {
    let bool_type = |name: &str| {
        HostType::new_bool(
            name,
            "test/tb",
            |s: &str| match s {
                "true" => Ok(true),
                "false" => Ok(false),
                _ => Err(EngineError::new(
                    SqlState::InvalidTextRepresentation,
                    format!("invalid input syntax for type tb: \"{s}\""),
                )),
            },
            |v: bool| v.to_string(),
        )
    };
    let tm_in = |_: &[i64]| -> jed::Result<i32> { Ok(0) };
    let tm_out = |_: i32| String::new();
    // A bool type takes no typmod, by either form.
    for ty in [
        bool_type("tb").with_typmod(tm_in, tm_out, |b: &[u8], _: i32, _: bool| Ok(b.to_vec())),
        bool_type("tb").with_int_typmod(tm_in, tm_out, |v: i64, _: i32, _: bool| Ok(v)),
    ] {
        match Environment::builder().register_type(ty) {
            Ok(_) => panic!("a bool type with a typmod registered"),
            Err(e) => {
                assert_eq!(e.code(), "22023", "{}", e.message);
                assert_eq!(
                    e.message,
                    "host type tb: a bool class takes no type modifier"
                );
            }
        }
    }
    for name in ["bool", "boolean"] {
        assert_eq!(
            state_of(Environment::builder().register_type(bool_type(name))),
            "42710",
            "register_type({name})"
        );
    }
    let ty = bool_type("tb");
    let h = ty.handle();
    let b = Environment::builder()
        .register_type(ty)
        .unwrap()
        .register_type(num_type("ti", HostIntClass::Int64))
        .unwrap();
    // A bool-class type may register a GiST opclass, as an integer-class one may (§7 step 7c).
    let op = HostGistOpclass {
        predicate_bounds: Vec::new(),
        ordering: Vec::new(),
        component_id: String::new(),
        version: 0,
        name: "tb_ops".to_string(),
        operators: Vec::new(),
        leaf_key: Some(Arc::new(|b: &[u8]| b.to_vec())),
        union: Some(Arc::new(|a: &[u8], _: &[u8]| a.to_vec())),
        canonical_union: false,
        consistent: Some(Arc::new(|_: &[u8], _: &str, _: &Value| true)),
    };
    if let Err(e) = b.clone().register_gist_opclass("tb", op) {
        panic!("register_gist_opclass on bool: {}", e.message);
    }
    let db = Database::create_memory(MemoryOptions {
        environment: b.build(),
        page_size: 256,
        ..Default::default()
    })
    .unwrap();
    assert_eq!(
        run(&db, "CREATE TABLE t (id i32 PRIMARY KEY, v tb, w ti)"),
        ""
    );
    // A bound parameter: a value of the type in its form, by the handle or by name, or a text value
    // the input reads; a value in another class's form is 22000; any other value is 42804.
    for (i, (v, want)) in [
        (h.bool_value(true), ""),
        (Value::host_bool("tb", false), ""),
        (Value::Text("true".to_string()), ""),
        (Value::Text("maybe".to_string()), "22P02"),
        (Value::host_int("tb", 1), "22000"),
        (Value::host("tb", vec![1]), "22000"),
        (Value::Bool(true), "42804"),
        (Value::host_bool("ti", true), "42804"),
    ]
    .into_iter()
    .enumerate()
    {
        assert_eq!(
            exec_state(
                &db,
                "INSERT INTO t (id, v) VALUES ($1, $2)",
                &[Value::Int(i as i64), v.clone()]
            ),
            want,
            "bind {i} ({v:?})"
        );
    }
    // A boolean bound for an integer-class type is 22000 (built in another class's form), and the
    // text names the class's form.
    let mut s = db.session(SessionOptions::default());
    match s.query_outcome(
        "INSERT INTO t (id, w) VALUES (9, $1)",
        &[Value::host_bool("ti", true)],
    ) {
        Ok(_) => panic!("a boolean for ti was stored"),
        Err(e) => {
            assert_eq!(e.code(), "22000", "{}", e.message);
            assert_eq!(
                e.message,
                "a value of host type ti must be built from an integer"
            );
        }
    }
    match s.query_outcome(
        "INSERT INTO t (id, v) VALUES (10, $1)",
        &[Value::host_int("tb", 1)],
    ) {
        Ok(_) => panic!("an integer for tb was stored"),
        Err(e) => assert_eq!(
            e.message,
            "a value of host type tb must be built from a boolean"
        ),
    }
    let rows = match s
        .query_outcome("SELECT v FROM t WHERE v IS NOT NULL ORDER BY id", &[])
        .unwrap()
    {
        Outcome::Query { rows, .. } => rows,
        Outcome::Statement { .. } => panic!("expected rows"),
    };
    let mut got = Vec::new();
    for row in &rows {
        let v = &row[0];
        let b = v.as_host_bool().unwrap_or_else(|| panic!("{v:?}"));
        assert_eq!(v.as_host_int(), None, "{v:?}");
        assert_eq!(v.host_body(), None, "{v:?}");
        assert_eq!(v.host_type_name(), Some("tb"), "{v:?}");
        assert_eq!(v.render(), b.to_string(), "{v:?}");
        got.push(v.render());
    }
    assert_eq!(got.join(" "), "true false true");
    assert_eq!(Value::Bool(true).as_host_bool(), None);
    assert_eq!(h.bool_value(true).as_host_int(), None);
}

/// f32 and f64 are the preloaded types of classes float32 and float64 (layout-classes.md §13.7
/// 7f): their names (aliases included) are built-in names, their values stay inline and are never
/// host values, a host function over one resolves and receives the inline value, and each type's
/// identity is its own (f32 is never f64, and neither is an integer). A reopen keeps `real`,
/// `double precision` and `f32[]` columns bound to their own entries. The entries themselves are
/// src/host_type.rs `floats_are_preloaded_entries`. Mirrors impl/go TestFloatsArePreloadedTypes.
#[test]
fn floats_are_preloaded_types() {
    let b = Environment::builder();
    for name in [
        "f32",
        "f64",
        "real",
        "float4",
        "float",
        "float8",
        "double precision",
    ] {
        let state = state_of(b.clone().register_type(num_type(name, HostIntClass::Int64)));
        if !name.contains(' ') {
            assert_eq!(state, "42710", "register_type({name})");
        } else {
            // A multi-word alias is not a host type name at all (42602 before the built-in check).
            assert_ne!(state, "", "register_type({name:?}) succeeded");
        }
    }
    let saw = Arc::new(std::sync::Mutex::new(Vec::<Value>::new()));
    let (seen64, seen32) = (saw.clone(), saw.clone());
    let mut b = b
        .register_type(num_type("n64", HostIntClass::Int64))
        .unwrap();
    for f in [
        HostFunction::new(
            "f64_twice",
            vec!["double precision"],
            "f64",
            Box::new(move |_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                seen64.lock().unwrap().push(a[0].clone());
                match a[0] {
                    Value::Float64(f) => Ok(Value::Float64(2.0 * f)),
                    ref v => panic!("f64_twice({v:?})"),
                }
            }),
        ),
        HostFunction::new(
            "f32_half",
            vec!["real"],
            "f32",
            Box::new(move |_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                seen32.lock().unwrap().push(a[0].clone());
                match a[0] {
                    Value::Float32(f) => Ok(Value::Float32(f / 2.0)),
                    ref v => panic!("f32_half({v:?})"),
                }
            }),
        ),
        HostFunction::new(
            "f32_to_f64",
            vec!["f32"],
            "f64",
            Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| match a[0] {
                Value::Float32(f) => Ok(Value::Float64(f64::from(f))),
                ref v => panic!("f32_to_f64({v:?})"),
            }),
        ),
    ] {
        b = b.register_function(f).unwrap();
    }
    // A cast between two floats is between two built-in types, which no host owns
    // (builtin-registration.md D1): 42501, whether or not the pair has one.
    assert_eq!(
        state_of(b.clone().register_cast(HostCast::new(
            "f32",
            "f64",
            "f32_to_f64",
            CastContext::Explicit
        ))),
        "42501",
        "register_cast(f32, f64)"
    );
    let env = b.build();
    let path = tmp("float_preloaded.jed");
    let db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                environment: env.clone(),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    for sql in [
        "CREATE TABLE t (id i32 PRIMARY KEY, r real, d double precision, fa f32[], n n64)",
        "INSERT INTO t VALUES (1, 1.5, 21, '{0.1,NaN}', '7')",
    ] {
        assert_eq!(run(&db, sql), "", "{sql}");
    }
    db.close().unwrap();

    let db = open(&path, env);
    let one = |sql: &str| -> Value {
        let mut s = db.session(SessionOptions::default());
        match s.query_outcome(sql, &[]) {
            Ok(Outcome::Query { mut rows, .. }) => rows.remove(0).remove(0),
            other => panic!("{sql}: {other:?}"),
        }
    };
    for sql in [
        "SELECT f64_twice(21)",
        "SELECT f64_twice(d) FROM t",
        "SELECT f64_twice(21::f64)",
    ] {
        saw.lock().unwrap().clear();
        let v = one(sql);
        assert_eq!(v, Value::Float64(42.0), "{sql}");
        assert_eq!(v.host_type_name(), None, "{sql}");
        assert_eq!(v.host_body(), None, "{sql}");
        assert_eq!(v.render(), "42", "{sql}");
        assert_eq!(
            *saw.lock().unwrap(),
            vec![Value::Float64(21.0)],
            "{sql}: the argument is an inline f64"
        );
    }
    saw.lock().unwrap().clear();
    let v = one("SELECT f32_half(r) FROM t");
    assert_eq!(v, Value::Float32(0.75));
    assert_eq!(v.host_type_name(), None);
    assert_eq!(v.render(), "0.75");
    assert_eq!(
        *saw.lock().unwrap(),
        vec![Value::Float32(1.5)],
        "the argument is an inline f32"
    );
    let v = one("SELECT r FROM t");
    assert_eq!(v, Value::Float32(1.5));
    assert_eq!(v.host_type_name(), None);
    assert_eq!(one("SELECT d FROM t").as_host_int(), None);
    assert_eq!(one("SELECT n FROM t").host_type_name(), Some("n64"));
    // A host type compared with a float has no operator (42883); stored into one it is 42804
    // (layout-classes.md §13.7 7f item 4).
    for sql in [
        "SELECT n = d FROM t",
        "SELECT d = n FROM t",
        "SELECT n = r FROM t",
        "UPDATE t SET d = n",
        "UPDATE t SET n = d",
    ] {
        assert_eq!(exec_state(&db, sql, &[]), mismatch_code(sql), "{sql}");
    }
    // The float(p) precision typmod stays unaccepted (float.md §2).
    assert_eq!(exec_state(&db, "SELECT 1::float(53)", &[]), "0A000");
    // The column types after the reopen: each is its own scalar (f32 is never f64, nor i32).
    {
        use jed::types::{ScalarType, Type};
        let t = db.table("t").expect("table t");
        assert_eq!(
            t.columns[1].ty,
            Type::Scalar(ScalarType::Float32),
            "column r"
        );
        assert_eq!(
            t.columns[2].ty,
            Type::Scalar(ScalarType::Float64),
            "column d"
        );
        assert_eq!(
            t.columns[3].ty,
            Type::Array(Box::new(Type::Scalar(ScalarType::Float32))),
            "column fa"
        );
        for i in [1, 2] {
            let ty = &t.columns[i].ty;
            assert!(!ty.is_host() && ty.is_float() && !ty.is_integer(), "{ty:?}");
        }
    }
    assert_eq!(
        run(
            &db,
            "SELECT type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal"
        ),
        "i32; f32; f64; f32[]; n64"
    );
    // DDL over the names answers as over any built-in type name (here bool).
    for ddl in [
        "DROP TYPE {}",
        "ALTER TYPE {} ADD VALUE 'x'",
        "ALTER TYPE {} RENAME TO z",
        "CREATE TYPE {} AS ENUM ('a')",
    ] {
        let want = exec_state(&db, &ddl.replace("{}", "bool"), &[]);
        for name in ["f32", "f64", "real", "float8"] {
            let got = exec_state(&db, &ddl.replace("{}", name), &[]);
            assert_eq!(
                got, want,
                "{ddl}: {name} answers {got:?}, bool answers {want:?}"
            );
        }
    }
    db.close().unwrap();
    let _ = std::fs::remove_file(&path);
}

/// text and bpchar are the preloaded types of class varbytes (layout-classes.md §13.7 7g): their
/// names (aliases and the char(n) spellings included) are built-in names, their values stay inline
/// and are never host values or bodies (bytea shares the class and is held as a body), a host
/// function over text resolves and receives the inline value, and each type's identity is its own
/// (text is never bpchar, bytea or json; varchar(n) is text with a typmod). A host varbytes type of
/// category S is still not text. A reopen keeps varchar(10), char(5), a collated text and text[]
/// with their typmods and collations. The entries themselves are src/host_type.rs
/// `string_types_are_preloaded_entries`. Mirrors impl/go TestStringTypesArePreloadedTypes.
#[test]
fn string_types_are_preloaded_types() {
    let input = |s: &str| -> jed::Result<Vec<u8>> { Ok(s.as_bytes().to_vec()) };
    let output = |b: &[u8]| String::from_utf8_lossy(b).into_owned();
    let unicode = std::fs::read(
        std::path::Path::new(env!("CARGO_MANIFEST_DIR"))
            .join("../../spec/collation/fixtures/unicode.jucd"),
    )
    .expect("read unicode.jucd");
    let b = Environment::builder()
        .load_unicode_data(&unicode)
        .expect("load unicode.jucd");
    for name in [
        "text",
        "varchar",
        "string",
        "bpchar",
        "char",
        "character",
        "character varying",
    ] {
        let state = state_of(
            b.clone()
                .register_type(HostType::new(name, "test/t", input, output)),
        );
        if !name.contains(' ') {
            assert_eq!(state, "42710", "register_type({name})");
        } else {
            // A multi-word alias is not a host type name at all (42602 before the built-in check).
            assert_ne!(state, "", "register_type({name:?}) succeeded");
        }
    }
    // A host type of class varbytes and category S is still not text.
    let mut b = b
        .register_type(HostType::new("label", "test/label", input, output).with_category('S'))
        .unwrap();
    let saw = Arc::new(std::sync::Mutex::new(Vec::<Value>::new()));
    let seen = saw.clone();
    for f in [
        HostFunction::new(
            "shout",
            vec!["text"],
            "text",
            Box::new(move |_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                seen.lock().unwrap().push(a[0].clone());
                match &a[0] {
                    Value::Text(s) => Ok(Value::Text(s.to_uppercase() + "!")),
                    v => panic!("shout({v:?})"),
                }
            }),
        ),
        HostFunction::new(
            "text_to_bpchar",
            vec!["text"],
            "bpchar",
            Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| match &a[0] {
                Value::Text(s) => Ok(Value::Bpchar(s.clone())),
                v => panic!("text_to_bpchar({v:?})"),
            }),
        ),
    ] {
        b = b.register_function(f).unwrap();
    }
    // A cast between two string types is between two built-in types, which no host owns
    // (builtin-registration.md D1): 42501, whether or not the pair has one.
    for (src, dst) in [("text", "bpchar"), ("varchar", "bpchar")] {
        assert_eq!(
            state_of(b.clone().register_cast(HostCast::new(
                src,
                dst,
                "text_to_bpchar",
                CastContext::Explicit
            ))),
            "42501",
            "register_cast({src}, {dst})"
        );
    }
    let env = b.build();
    let path = tmp("string_preloaded.jed");
    let db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                environment: env.clone(),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    for sql in [
        r#"CREATE TABLE t (id i32 PRIMARY KEY, s text, v varchar(10), c char(5), u text COLLATE "unicode", ta text[], l label)"#,
        "INSERT INTO t VALUES (1, 'ab', 'cd', 'ef', 'b', '{x,y}', 'lab')",
        "INSERT INTO t VALUES (2, 'zz', 'zz', 'zz', 'B', '{}', 'z')",
    ] {
        assert_eq!(run(&db, sql), "", "{sql}");
    }
    db.close().unwrap();

    let db = open(&path, env);
    let one = |sql: &str| -> Value {
        let mut s = db.session(SessionOptions::default());
        match s.query_outcome(sql, &[]) {
            Ok(Outcome::Query { mut rows, .. }) => rows.remove(0).remove(0),
            other => panic!("{sql}: {other:?}"),
        }
    };
    for (sql, want, arg) in [
        ("SELECT shout('ab')", "AB!", "ab"),
        ("SELECT shout(s) FROM t WHERE id = 1", "AB!", "ab"),
        ("SELECT shout(v) FROM t WHERE id = 1", "CD!", "cd"),
        ("SELECT shout('ab'::varchar(1) || 'b')", "AB!", "ab"),
    ] {
        saw.lock().unwrap().clear();
        let v = one(sql);
        assert_eq!(v, Value::Text(want.to_string()), "{sql}");
        assert_eq!(v.host_type_name(), None, "{sql}");
        assert_eq!(v.host_body(), None, "{sql}");
        assert_eq!(
            *saw.lock().unwrap(),
            vec![Value::Text(arg.to_string())],
            "{sql}: the argument is an inline text"
        );
    }
    match one("SELECT c FROM t WHERE id = 1") {
        Value::Bpchar(ref s) => assert_eq!(s, "ef   ", "the padded bpchar"),
        v => panic!("SELECT c = {v:?}, want the padded bpchar"),
    }
    assert_eq!(
        one("SELECT l::text FROM t WHERE id = 1"),
        Value::Text("lab".to_string()),
        "the I/O cast's text"
    );
    // The unicode column orders by its collation ('b' < 'B'), the C one by bytes.
    assert_eq!(
        one("SELECT string_agg(u, ',' ORDER BY u) FROM t"),
        Value::Text("b,B".to_string())
    );
    // `||` with text holds text by role (7g item 2): the host value reaches it through its output.
    assert_eq!(
        one("SELECT l || s FROM t WHERE id = 1"),
        Value::Text("labab".to_string())
    );
    // A host varbytes type compared with a string type has no operator (42883); stored into one it
    // is 42804, whatever its category.
    for sql in [
        "SELECT l = s FROM t",
        "SELECT s = l FROM t",
        "SELECT l = c FROM t",
        "SELECT v = l FROM t",
        "UPDATE t SET s = l",
        "UPDATE t SET l = s",
        "UPDATE t SET c = l",
        r#"SELECT l COLLATE "unicode" FROM t"#,
    ] {
        assert_eq!(exec_state(&db, sql, &[]), mismatch_code(sql), "{sql}");
    }
    // The column types after the reopen: each is its own scalar, with its own typmod and collation
    // (varchar(10) is text, char(5) is bpchar, neither is bytea).
    {
        use jed::types::{ScalarType, Type};
        let t = db.table("t").expect("table t");
        let c = &t.columns;
        for (i, s) in [
            (1, ScalarType::Text),
            (2, ScalarType::Text),
            (3, ScalarType::Bpchar),
            (4, ScalarType::Text),
        ] {
            assert_eq!(c[i].ty, Type::Scalar(s), "column {i}");
            assert!(
                !c[i].ty.is_host() && !c[i].ty.is_bytea() && c[i].ty.is_collatable(),
                "column {i}"
            );
        }
        assert_eq!(
            (c[1].varchar_len, c[2].varchar_len, c[3].varchar_len),
            (None, Some(10), Some(5)),
            "length typmods"
        );
        assert_eq!(
            (c[1].collation.as_deref(), c[4].collation.as_deref()),
            (None, Some("unicode")),
            "collations"
        );
        assert_eq!(
            c[5].ty,
            Type::Array(Box::new(Type::Scalar(ScalarType::Text))),
            "column ta"
        );
        assert!(c[5].ty.is_collatable(), "column ta");
        assert!(
            c[6].ty.is_host() && !c[6].ty.is_collatable() && !c[6].ty.is_text_like(),
            "column l: {:?}",
            c[6].ty
        );
    }
    assert_eq!(
        run(
            &db,
            "SELECT type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal"
        ),
        "i32; text; varchar(10); bpchar(5); text; text[]; label"
    );
    // DDL over the names answers as over any built-in type name (here bool).
    for ddl in [
        "DROP TYPE {}",
        "ALTER TYPE {} ADD VALUE 'x'",
        "ALTER TYPE {} RENAME TO z",
        "CREATE TYPE {} AS ENUM ('a')",
    ] {
        let want = exec_state(&db, &ddl.replace("{}", "bool"), &[]);
        for name in ["text", "varchar", "bpchar", "string"] {
            let got = exec_state(&db, &ddl.replace("{}", name), &[]);
            assert_eq!(
                got, want,
                "{ddl}: {name} answers {got:?}, bool answers {want:?}"
            );
        }
    }
    db.close().unwrap();
    let _ = std::fs::remove_file(&path);
}

/// decimal and interval are the preloaded types of classes decimal and interval (layout-classes.md
/// §13.7 7h): their names (aliases included) are built-in names, their values stay inline and are
/// never host values, a host function over one resolves and receives the inline value, each type's
/// identity is its own (decimal is never interval nor an integer), the typmods stay intrinsic, and a
/// table column's stored decimal slot is the entry's typmod-to-width rule (7h item 2). A reopen
/// keeps numeric(4,1), (12,2), (24,4), (50,2), numeric, interval year, interval(3) and
/// numeric(5,2)[] with their typmods and slots. The entries themselves are src/host_type.rs
/// `decimal_interval_are_preloaded_entries`. Mirrors impl/go TestDecimalIntervalArePreloadedTypes.
#[test]
fn decimal_interval_are_preloaded_types() {
    use jed::interval::Interval;
    let b = Environment::builder();
    for name in ["decimal", "numeric", "dec", "interval"] {
        assert_eq!(
            state_of(b.clone().register_type(num_type(name, HostIntClass::Int64))),
            "42710",
            "register_type({name})"
        );
        // interval has no scalar member (builtin-registration.md §3.6 item 5).
        assert_eq!(
            jed::types::ScalarType::from_name(name).is_some(),
            name != "interval",
            "{name} is a scalar name"
        );
        assert!(
            jed::host_type::builtin_type_name(name),
            "{name} is a built-in name"
        );
    }
    let saw = Arc::new(std::sync::Mutex::new(Vec::<Value>::new()));
    let (seen_dec, seen_iv) = (saw.clone(), saw.clone());
    let mut b = b
        .register_type(num_type("n64", HostIntClass::Int64))
        .unwrap();
    for f in [
        HostFunction::new(
            "dec_twice",
            vec!["numeric"],
            "decimal",
            Box::new(move |_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                seen_dec.lock().unwrap().push(a[0].clone());
                match &a[0] {
                    Value::Decimal(d) => Ok(Value::Decimal(d.add(d)?)),
                    v => panic!("dec_twice({v:?})"),
                }
            }),
        ),
        HostFunction::new(
            "iv_days",
            vec!["interval"],
            "i64",
            Box::new(move |_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                seen_iv.lock().unwrap().push(a[0].clone());
                match &a[0] {
                    Value::Interval(iv) => Ok(Value::Int(i64::from(iv.days))),
                    v => panic!("iv_days({v:?})"),
                }
            }),
        ),
        HostFunction::new(
            "dec_to_iv",
            vec!["decimal"],
            "interval",
            Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| {
                Ok(Value::Interval(Interval {
                    months: 0,
                    days: 0,
                    micros: 0,
                }))
            }),
        ),
    ] {
        b = b.register_function(f).unwrap();
    }
    // A cast between decimal and interval is between two built-in types, which no host owns
    // (builtin-registration.md D1): 42501.
    for src in ["decimal", "numeric"] {
        assert_eq!(
            state_of(b.clone().register_cast(HostCast::new(
                src,
                "interval",
                "dec_to_iv",
                CastContext::Implicit
            ))),
            "42501",
            "register_cast({src}, interval)"
        );
    }
    let env = b.build();
    let path = tmp("decimal_interval_preloaded.jed");
    let db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                environment: env.clone(),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    for sql in [
        "CREATE TABLE t (id i32 PRIMARY KEY, a numeric(4,1), b numeric(12,2), c numeric(24,4), \
         d numeric(50,2), e numeric, y interval year, s interval(3), da numeric(5,2)[], n n64)",
        "INSERT INTO t VALUES (1, 1.25, 2.5, 3.5, 4.5, 21, '3 years 2 months', \
         '4 days 1.23456 seconds', '{1.005,2}', '7')",
    ] {
        assert_eq!(run(&db, sql), "", "{sql}");
    }
    db.close().unwrap();

    let db = open(&path, env);
    let one = |sql: &str| -> Value {
        let mut s = db.session(SessionOptions::default());
        match s.query_outcome(sql, &[]) {
            Ok(Outcome::Query { mut rows, .. }) => rows.remove(0).remove(0),
            other => panic!("{sql}: {other:?}"),
        }
    };
    for sql in [
        "SELECT dec_twice(21)",
        "SELECT dec_twice(e) FROM t",
        "SELECT dec_twice(21::numeric(4,1)) / 1.0",
    ] {
        saw.lock().unwrap().clear();
        let v = one(sql);
        assert!(
            matches!(v, Value::Decimal(_)) && v.render().starts_with("42"),
            "{sql} = {v:?}, want the decimal 42"
        );
        assert_eq!(v.host_type_name(), None, "{sql}");
        assert_eq!(v.host_body(), None, "{sql}");
        let seen = saw.lock().unwrap();
        assert!(
            seen.len() == 1 && matches!(seen[0], Value::Decimal(_)),
            "{sql}: the argument is an inline decimal: {seen:?}"
        );
    }
    for sql in ["SELECT iv_days(s) FROM t", "SELECT iv_days('4 days')"] {
        saw.lock().unwrap().clear();
        assert_eq!(one(sql), Value::Int(4), "{sql}");
        let seen = saw.lock().unwrap();
        assert!(
            seen.len() == 1 && matches!(seen[0], Value::Interval(_)),
            "{sql}: the argument is an inline interval: {seen:?}"
        );
    }
    // The typmods stay intrinsic: numeric(4,1) rounded on store, interval year cut, interval(3)
    // rounded.
    for (sql, want) in [
        ("SELECT a FROM t", "1.3"),
        ("SELECT y FROM t", "3 years"),
        ("SELECT s FROM t", "4 days 00:00:01.235"),
        ("SELECT da FROM t", "{1.01,2.00}"),
        ("SELECT c FROM t", "3.5000"),
    ] {
        let v = one(sql);
        assert_eq!(v.render(), want, "{sql}");
        assert_eq!(v.host_type_name(), None, "{sql}");
    }
    // A host type compared with decimal or interval has no operator (42883); stored into one it is
    // 42804 (7h item 5).
    for sql in [
        "SELECT n = e FROM t",
        "SELECT e = n FROM t",
        "SELECT n = a FROM t",
        "SELECT n = s FROM t",
        "UPDATE t SET e = n",
        "UPDATE t SET n = e",
        "UPDATE t SET s = n",
    ] {
        assert_eq!(exec_state(&db, sql, &[]), mismatch_code(sql), "{sql}");
    }
    // The column types after the reopen: each is its own scalar with its own typmod, and the stored
    // slot is the width rule's (2, 8, 16, variable, variable).
    {
        use jed::catalog::{ColType, EnumMap, store_col_type};
        use jed::types::{DecimalTypmod, ScalarType, Type};
        let t = db.table("t").expect("table t");
        let c = &t.columns;
        for (i, s) in [
            (1, ScalarType::Decimal),
            (2, ScalarType::Decimal),
            (3, ScalarType::Decimal),
            (4, ScalarType::Decimal),
            (5, ScalarType::Decimal),
        ] {
            assert_eq!(c[i].ty, Type::Scalar(s), "column {i}");
            assert!(!c[i].ty.is_host() && !c[i].ty.is_integer(), "column {i}");
        }
        // interval has no scalar member: its column is its entry (builtin-registration.md §3.6
        // item 5).
        for i in [6, 7] {
            assert!(c[i].ty.is_interval() && c[i].ty.is_host(), "column {i}");
            assert!(!c[i].ty.is_integer(), "column {i}");
        }
        let slot = |i: usize| store_col_type(&c[i], &Default::default(), &EnumMap::new());
        for (i, precision, scale, width) in [
            (1, 4, 1, Some(2)),
            (2, 12, 2, Some(8)),
            (3, 24, 4, Some(16)),
            (4, 50, 2, None),
        ] {
            assert_eq!(
                c[i].decimal,
                Some(DecimalTypmod { precision, scale }),
                "column {} typmod",
                c[i].name
            );
            match (slot(i), width) {
                (
                    ColType::FixedDecimal {
                        width: w,
                        scale: sc,
                    },
                    Some(want),
                ) => {
                    assert_eq!((w, sc), (want, scale), "column {} slot", c[i].name)
                }
                (ColType::Scalar(ScalarType::Decimal), None) => {}
                (ct, _) => panic!("column {} slot {ct:?}, want {width:?}", c[i].name),
            }
        }
        assert_eq!(c[5].decimal, None, "column e typmod");
        assert_eq!(
            slot(5),
            ColType::Scalar(ScalarType::Decimal),
            "column e slot"
        );
        assert_eq!(c[6].temporal.map(|t| t.fields != 0), Some(true), "column y");
        assert_eq!(
            c[7].temporal.map(|t| t.precision),
            Some(Some(3)),
            "column s"
        );
        assert_eq!(
            c[8].ty,
            Type::Array(Box::new(Type::Scalar(ScalarType::Decimal))),
            "column da"
        );
        assert_eq!(
            c[8].decimal,
            Some(DecimalTypmod {
                precision: 5,
                scale: 2
            }),
            "column da typmod"
        );
    }
    assert_eq!(
        run(
            &db,
            "SELECT type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal"
        ),
        "i32; decimal(4,1); decimal(12,2); decimal(24,4); decimal(50,2); decimal; interval year; \
         interval(3); decimal(5,2)[]; n64"
    );
    // DDL over the names answers as over any built-in type name (here bool).
    for ddl in [
        "DROP TYPE {}",
        "ALTER TYPE {} ADD VALUE 'x'",
        "ALTER TYPE {} RENAME TO z",
        "CREATE TYPE {} AS ENUM ('a')",
    ] {
        let want = exec_state(&db, &ddl.replace("{}", "bool"), &[]);
        for name in ["decimal", "numeric", "dec", "interval"] {
            let got = exec_state(&db, &ddl.replace("{}", name), &[]);
            assert_eq!(
                got, want,
                "{ddl}: {name} answers {got:?}, bool answers {want:?}"
            );
        }
    }
    db.close().unwrap();
    let _ = std::fs::remove_file(&path);
}

/// json, jsonb and jsonpath are the seventeenth to nineteenth preloaded types (layout-classes.md
/// §13.7 7j): their names are built-in names, their values stay inline and are never host values
/// or bodies, json and jsonpath are not comparable (42883 with today's texts), a host varbytes type
/// compared with or stored into one answers as before (7j item 6), a jsonpath table column stays
/// 0A000 however it is declared while a jsonpath array element or composite field is admitted and
/// holds only NULL (7j item 2), and a reopen keeps json, jsonb, json[] and jsonb[]. A host function
/// over json or jsonb receives the inline value of a literal argument, and one over any of the three
/// takes an expression of its type, a jsonpath literal read by jsonpath's input into its canonical
/// text (host-types.md §2.2). The entries themselves are src/host_type.rs
/// `json_types_are_preloaded_entries`.
/// Mirrors impl/go TestJSONTypesArePreloadedTypes.
#[test]
fn json_types_are_preloaded_types() {
    let input = |s: &str| -> jed::Result<Vec<u8>> { Ok(s.as_bytes().to_vec()) };
    let output = |b: &[u8]| String::from_utf8_lossy(b).into_owned();
    let b = Environment::builder();
    for name in ["json", "jsonb", "jsonpath"] {
        assert_eq!(
            state_of(
                b.clone()
                    .register_type(HostType::new(name, "test/t", input, output))
            ),
            "42710",
            "register_type({name})"
        );
        assert!(
            jed::types::Type::builtin_named(name).is_some(),
            "{name} is a built-in type"
        );
        assert!(
            jed::host_type::builtin_type_name(name),
            "{name} is a built-in name"
        );
    }
    let saw = Arc::new(std::sync::Mutex::new(Vec::<Value>::new()));
    let (seen_json, seen_jsonb, seen_path) = (saw.clone(), saw.clone(), saw.clone());
    let mut b = b
        .register_type(HostType::new("hv", "test/hv", input, output))
        .unwrap();
    for f in [
        HostFunction::new(
            "json_kind",
            vec!["json"],
            "text",
            Box::new(move |_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                seen_json.lock().unwrap().push(a[0].clone());
                Ok(Value::Text(a[0].render()))
            }),
        ),
        HostFunction::new(
            "jsonb_kind",
            vec!["jsonb"],
            "text",
            Box::new(move |_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                seen_jsonb.lock().unwrap().push(a[0].clone());
                Ok(Value::Text(a[0].render()))
            }),
        ),
        HostFunction::new(
            "jsonpath_kind",
            vec!["jsonpath"],
            "text",
            Box::new(move |_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                seen_path.lock().unwrap().push(a[0].clone());
                Ok(Value::Text(a[0].render()))
            }),
        ),
        HostFunction::new(
            "to_doc",
            vec!["text"],
            "json",
            Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| Ok(Value::Json(a[0].render()))),
        ),
    ] {
        b = b.register_function(f).unwrap();
    }
    // A cast between two json types is between two built-in types, which no host owns
    // (builtin-registration.md D1): 42501 before the function is looked up.
    for (src, dst, want) in [
        ("json", "jsonb", "42501"),
        ("jsonb", "json", "42501"),
        ("jsonpath", "json", "42501"),
        ("text", "json", "42501"),
    ] {
        assert_eq!(
            state_of(b.clone().register_cast(HostCast::new(
                src,
                dst,
                "to_doc",
                CastContext::Explicit
            ))),
            want,
            "register_cast({src}, {dst})"
        );
    }
    let env = b.build();
    let path = tmp("json_preloaded.jed");
    let db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                environment: env.clone(),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    for sql in [
        "CREATE TABLE t (id i32 PRIMARY KEY, a json, b jsonb, aa json[], ba jsonb[], h hv)",
        r#"INSERT INTO t VALUES (1, '{"k": 1, "k": 2}', '{"z": 1, "a": 2}', '{"[1]"}', ARRAY['{"x":1}'::jsonb], 'h1')"#,
    ] {
        assert_eq!(run(&db, sql), "", "{sql}");
    }
    db.close().unwrap();

    let db = open(&path, env);
    let one = |sql: &str| -> Value {
        let mut s = db.session(SessionOptions::default());
        match s.query_outcome(sql, &[]) {
            Ok(Outcome::Query { mut rows, .. }) => rows.remove(0).remove(0),
            other => panic!("{sql}: {other:?}"),
        }
    };
    // A host function over json or jsonb receives the inline value of a literal argument.
    saw.lock().unwrap().clear();
    assert_eq!(
        one(r#"SELECT json_kind('{"x" : 1}')"#),
        Value::Text(r#"{"x" : 1}"#.into())
    );
    assert_eq!(
        one(r#"SELECT jsonb_kind('{"y": 2, "a": 1}')"#),
        Value::Text(r#"{"a": 1, "y": 2}"#.into())
    );
    {
        let seen = saw.lock().unwrap();
        assert!(
            seen.len() == 2
                && matches!(&seen[0], Value::Json(s) if s == r#"{"x" : 1}"#)
                && matches!(seen[1], Value::Jsonb(_)),
            "the arguments are the inline json and jsonb: {seen:?}"
        );
    }
    let v = one("SELECT to_doc('[1]')");
    assert_eq!(v, Value::Json("[1]".into()));
    assert_eq!(v.host_type_name(), None);
    // A json- or jsonb-typed expression argument reaches the host function, and a host function
    // over jsonpath takes a path, a bare string literal read by jsonpath's input into its canonical
    // text (host-types.md §2.2).
    for (sql, want) in [
        ("SELECT json_kind(a) FROM t", r#"{"k": 1, "k": 2}"#),
        (r#"SELECT json_kind('{"x" : 1}'::json)"#, r#"{"x" : 1}"#),
        ("SELECT jsonb_kind(b) FROM t", r#"{"a": 2, "z": 1}"#),
        ("SELECT jsonpath_kind('$.a')", r#"$."a""#),
        ("SELECT jsonpath_kind('$ . a'::jsonpath)", r#"$."a""#),
    ] {
        assert_eq!(one(sql), Value::Text(want.into()), "{sql}");
    }
    {
        let seen = saw.lock().unwrap();
        assert!(
            seen.len() == 7 && matches!(&seen[6], Value::JsonPath(s) if s == r#"$."a""#),
            "the jsonpath argument is the inline canonical path: {seen:?}"
        );
    }
    for sql in [
        "SELECT a FROM t",
        "SELECT b FROM t",
        "SELECT aa[1] FROM t",
        "SELECT ba[1] FROM t",
    ] {
        let v = one(sql);
        assert!(
            matches!(v, Value::Json(_) | Value::Jsonb(_)),
            "{sql} = {v:?}, want an inline json value"
        );
        assert_eq!(v.host_type_name(), None, "{sql}");
        assert_eq!(v.host_body(), None, "{sql}");
    }
    // json and jsonpath are not comparable (42883, today's texts); a host varbytes type compared
    // with or stored into a json type answers as before (7j item 6).
    for (sql, want) in [
        (
            "SELECT a = a FROM t",
            "ERROR 42883: operator does not exist: json is not comparable",
        ),
        (
            "SELECT h = a FROM t",
            "ERROR 42883: operator does not exist: json is not comparable",
        ),
        (
            "SELECT a = h FROM t",
            "ERROR 42883: operator does not exist: json is not comparable",
        ),
        (
            "SELECT DISTINCT a FROM t",
            "ERROR 42883: could not identify an equality operator for type json",
        ),
        (
            "SELECT '$.a'::jsonpath = '$.a'::jsonpath",
            "ERROR 42883: operator does not exist: jsonpath is not comparable",
        ),
        (
            "SELECT h = b FROM t",
            "ERROR 42883: operator does not exist: hv = jsonb",
        ),
        (
            "SELECT b = h FROM t",
            "ERROR 42883: operator does not exist: jsonb = hv",
        ),
    ] {
        assert_eq!(run(&db, sql), want, "{sql}");
    }
    for sql in [
        "UPDATE t SET a = h",
        "UPDATE t SET b = h",
        "UPDATE t SET h = a",
        "UPDATE t SET h = b",
        "SELECT h::json FROM t",
        "SELECT b::hv FROM t",
    ] {
        assert_eq!(exec_state(&db, sql, &[]), mismatch_code(sql), "{sql}");
    }
    // A jsonpath table column holds the path's canonical text, however it is declared (format v75,
    // jsonpath.md §1; the staged limitation of 7j item 2 is gone).
    for sql in [
        "CREATE DOMAIN dp AS jsonpath",
        "CREATE TABLE p (a jsonpath)",
        "ALTER TABLE p ADD COLUMN b jsonpath",
        "CREATE TABLE pt AS SELECT '$.a'::jsonpath AS a",
        "CREATE MATERIALIZED VIEW pm AS SELECT '$.a'::jsonpath AS a",
        "CREATE TABLE pd (a dp)",
        "ALTER TABLE pd ADD COLUMN b dp",
        "INSERT INTO p VALUES ('$ . a', '$.b[*]')",
        "INSERT INTO pd VALUES ('$.c', '$.d')",
    ] {
        assert_eq!(run(&db, sql), "", "{sql}");
    }
    for (sql, want) in [
        ("SELECT a, b FROM p", r#"$."a"|$."b"[*]"#),
        ("SELECT a FROM pt", r#"$."a""#),
        ("SELECT a FROM pm", r#"$."a""#),
        ("SELECT a, b FROM pd", r#"$."c"|$."d""#),
    ] {
        assert_eq!(run(&db, sql), want, "{sql}");
    }
    // A jsonpath array element or composite field holds jsonpath values too.
    for sql in [
        "CREATE TABLE pa (id i32 PRIMARY KEY, a jsonpath[])",
        "INSERT INTO pa VALUES (1, ARRAY['$.a'::jsonpath])",
        r#"INSERT INTO pa VALUES (2, '{"$ . b"}')"#,
        "CREATE TYPE cp AS (x i32, j jsonpath)",
        "CREATE TABLE pc (id i32 PRIMARY KEY, c cp)",
        "INSERT INTO pc VALUES (1, ROW(1, NULL))",
        "INSERT INTO pc VALUES (2, ROW(1, '$.a'::jsonpath))",
    ] {
        assert_eq!(exec_state(&db, sql, &[]), "", "{sql}");
    }
    assert_eq!(
        run(&db, "SELECT a FROM pa ORDER BY id"),
        r#"{"$.\"a\""}; {"$.\"b\""}"#
    );
    assert_eq!(
        run(&db, "SELECT (c).j FROM pc ORDER BY id"),
        r#"NULL; $."a""#
    );
    // The column types after the reopen: json and jsonb, which have no scalar member
    // (builtin-registration.md §3.6 item 5), are their preloaded entries.
    {
        let t = db.table("t").expect("table t");
        let c = &t.columns;
        assert!(
            c[2].ty.is_host() && c[2].ty.is_jsonb(),
            "column {}",
            c[2].name
        );
        assert!(
            c[4].ty
                .array_element()
                .is_some_and(|e| e.is_host() && e.is_jsonb()),
            "column {}",
            c[4].name
        );
        assert!(c[1].ty.is_json(), "column {}", c[1].name);
        assert!(
            c[3].ty.array_element().is_some_and(|e| e.is_json()),
            "column {}",
            c[3].name
        );
    }
    assert_eq!(
        run(
            &db,
            "SELECT type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal"
        ),
        "i32; json; jsonb; json[]; jsonb[]; hv"
    );
    // DDL over the names answers as over any built-in type name (here bool).
    for ddl in [
        "DROP TYPE {}",
        "ALTER TYPE {} ADD VALUE 'x'",
        "ALTER TYPE {} RENAME TO z",
        "CREATE TYPE {} AS ENUM ('a')",
    ] {
        let want = exec_state(&db, &ddl.replace("{}", "bool"), &[]);
        for name in ["json", "jsonb", "jsonpath"] {
            let got = exec_state(&db, &ddl.replace("{}", name), &[]);
            assert_eq!(
                got, want,
                "{ddl}: {name} answers {got:?}, bool answers {want:?}"
            );
        }
    }
    db.close().unwrap();
    let _ = std::fs::remove_file(&path);
}

/// boolean is the tenth preloaded type, of class bool (layout-classes.md §13.7 7d): its names are
/// built-in names, its values stay inline and are never host values, a host function over it
/// receives the inline value, and a host type of the bool class is not boolean. The entry itself
/// is src/host_type.rs `boolean_is_a_preloaded_entry`. Mirrors impl/go TestBooleanIsAPreloadedType.
#[test]
fn boolean_is_a_preloaded_type() {
    let yn = HostType::new_bool(
        "yn",
        "test/yn",
        |s: &str| Ok(s == "y"),
        |v: bool| if v { "y" } else { "n" }.to_string(),
    );
    let saw = Arc::new(std::sync::Mutex::new(None::<Value>));
    let seen = saw.clone();
    let mut b = Environment::builder().register_type(yn).unwrap();
    for f in [
        HostFunction::new(
            "negate",
            vec!["boolean"],
            "bool",
            Box::new(move |_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                *seen.lock().unwrap() = Some(a[0].clone());
                match a[0] {
                    Value::Bool(v) => Ok(Value::Bool(!v)),
                    ref v => panic!("negate({v:?})"),
                }
            }),
        ),
        HostFunction::new(
            "yn",
            vec!["bool"],
            "yn",
            Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                Ok(Value::host_bool("yn", matches!(a[0], Value::Bool(true))))
            }),
        ),
    ] {
        b = b.register_function(f).unwrap();
    }
    let env = b.build();
    let path = tmp("bool_preloaded.jed");
    let db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                environment: env.clone(),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    for sql in [
        "CREATE TABLE t (id i32 PRIMARY KEY, b boolean, f yn, bs bool[])",
        "INSERT INTO t VALUES (1, true, 'y', '{t,f}')",
    ] {
        assert_eq!(run(&db, sql), "", "{sql}");
    }
    db.close().unwrap();

    let db = open(&path, env);
    let one = |sql: &str| -> Value {
        let mut s = db.session(SessionOptions::default());
        match s.query_outcome(sql, &[]) {
            Ok(Outcome::Query { mut rows, .. }) => rows.remove(0).remove(0),
            other => panic!("{sql}: {other:?}"),
        }
    };
    for sql in ["SELECT negate(true)", "SELECT negate(b) FROM t"] {
        *saw.lock().unwrap() = None;
        let v = one(sql);
        assert_eq!(v, Value::Bool(false), "{sql}");
        assert_eq!(v.host_type_name(), None, "{sql}");
        assert_eq!(
            *saw.lock().unwrap(),
            Some(Value::Bool(true)),
            "{sql}: the argument is an inline boolean"
        );
    }
    let v = one("SELECT f FROM t");
    assert_eq!(v.host_type_name(), Some("yn"));
    assert_eq!(v.as_host_bool(), Some(true));
    assert_eq!(v.render(), "y");
    assert_eq!(one("SELECT b FROM t").as_host_bool(), None);
    // A bool-class host type is not boolean (layout-classes.md §13.7 7d item 3).
    for sql in [
        "SELECT f = b FROM t",
        "SELECT b = f FROM t",
        "UPDATE t SET b = f",
        "UPDATE t SET f = b",
        "SELECT 1 FROM t WHERE f",
        "SELECT NOT f FROM t",
        "SELECT f AND b FROM t",
    ] {
        assert_eq!(exec_state(&db, sql, &[]), mismatch_code(sql), "{sql}");
    }
    // Nor does a bool-class value fill a host function's boolean argument, nor a boolean a
    // bool-class one: 42883.
    for sql in ["SELECT negate(f) FROM t", "SELECT yn(f) FROM t"] {
        assert_eq!(exec_state(&db, sql, &[]), "42883", "{sql}");
    }
    {
        use jed::types::{ScalarType, Type};
        let t = db.table("t").expect("table t");
        assert_eq!(t.columns[1].ty, Type::Scalar(ScalarType::Bool), "column b");
        assert_eq!(
            t.columns[3].ty,
            Type::Array(Box::new(Type::Scalar(ScalarType::Bool))),
            "column bs"
        );
        let ty = &t.columns[2].ty;
        assert!(ty.is_host(), "column f: {ty:?}");
        assert_eq!(ty.scalar(), ScalarType::Bool, "column f's carrier");
        assert_ne!(*ty, Type::Scalar(ScalarType::Bool), "column f");
    }
    assert_eq!(
        run(
            &db,
            "SELECT type FROM jed_columns WHERE table_name = 't' ORDER BY ordinal"
        ),
        "i32; boolean; yn; boolean[]"
    );
    db.close().unwrap();
    let _ = std::fs::remove_file(&path);
}

/// `cr` is a varbytes type whose typmod is the modifier itself, with `rule` as its class rule.
fn cr_type(rule: Option<fn(i32) -> HostClass>) -> HostType {
    let ty = HostType::new(
        "cr",
        "test/cr",
        |s: &str| Ok(s.as_bytes().to_vec()),
        |b: &[u8]| String::from_utf8_lossy(b).into_owned(),
    )
    .with_typmod(
        |mods: &[i64]| Ok(mods[0] as i32),
        |tm: i32| format!("({tm})"),
        |body: &[u8], _: i32, _: bool| Ok(body.to_vec()),
    );
    match rule {
        Some(rule) => ty.with_class_rule(rule),
        None => ty,
    }
}

/// `cr_rule` names bytes(n) for typmods 1 … 99 and, past that, the classes a rule may not name for
/// a bytes type: bool (100), bytes(0) (101), int16 (103); varbytes otherwise. (Go's "no class" case
/// has no Rust counterpart: `HostClass` has no empty value.)
fn cr_rule(tm: i32) -> HostClass {
    match tm {
        1..=99 => HostClass::Bytes(tm as usize),
        100 => HostClass::Bool,
        101 => HostClass::Bytes(0),
        103 => HostClass::Int16,
        _ => HostClass::Varbytes,
    }
}

/// A class rule's registration errors, the result-class errors where a typmod is resolved, the use's
/// class check (22000, which the layouts extension's tag cannot reach), and the reopen verdict when
/// the rule changes (host-types.md §2.5, §9; layout-classes.md §13.7 7i). Mirrors Go's
/// TestHostTypeClassRule.
#[test]
fn host_type_class_rule() {
    let input = |s: &str| -> jed::Result<Vec<u8>> { Ok(s.as_bytes().to_vec()) };
    let output = |b: &[u8]| String::from_utf8_lossy(b).into_owned();
    let tm_in = |_: &[i64]| -> jed::Result<i32> { Ok(1) };
    let tm_out = |_: i32| "(1)".to_string();
    let apply = |b: &[u8], _: i32, _: bool| -> jed::Result<Vec<u8>> { Ok(b.to_vec()) };
    let rule = |_: i32| HostClass::Bytes(1);
    for (ty, want) in [
        (
            HostType::new("m", "test/m", input, output).with_class_rule(rule),
            "a class rule needs a type modifier",
        ),
        (
            HostType::new("m", "test/m", input, output)
                .with_typmod(tm_in, tm_out, apply)
                .with_key(|b: &[u8]| b.to_vec())
                .with_class_rule(rule),
            "a class rule needs the class's own equality, order and key",
        ),
        (
            HostType::new("m", "test/m", input, output)
                .with_typmod(tm_in, tm_out, apply)
                .not_comparable()
                .with_class_rule(rule),
            "a class rule needs the class's own equality, order and key",
        ),
    ] {
        match Environment::builder().register_type(ty) {
            Err(e) => assert!(
                e.code() == "22023" && e.message.contains(want),
                "got {} {}, want 22023 {want:?}",
                e.code(),
                e.message
            ),
            Ok(_) => panic!("registered, want 22023 {want:?}"),
        }
    }
    // A type with a class rule takes no GiST opclass of its own.
    let b = Environment::builder()
        .register_type(cr_type(Some(cr_rule)))
        .unwrap();
    let op = HostGistOpclass {
        predicate_bounds: Vec::new(),
        ordering: Vec::new(),
        component_id: String::new(),
        version: 0,
        name: "cr_ops".to_string(),
        operators: Vec::new(),
        leaf_key: None,
        union: Some(Arc::new(|a: &[u8], _: &[u8]| a.to_vec())),
        canonical_union: false,
        consistent: Some(Arc::new(|_: &[u8], _: &str, _: &Value| true)),
    };
    match b.register_gist_opclass("cr", op) {
        Err(e) => assert!(
            e.code() == "22023"
                && e.message
                    .contains("a type with a class rule takes no GiST operator class"),
            "register_gist_opclass: {} {}",
            e.code(),
            e.message
        ),
        Ok(_) => panic!("register_gist_opclass registered, want 22023"),
    }

    let path = tmp("class_rule.jed");
    let env = |rule: Option<fn(i32) -> HostClass>| -> Environment {
        Environment::builder()
            .register_type(cr_type(rule))
            .unwrap()
            .build()
    };
    let db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                environment: env(Some(cr_rule)),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    // A rule naming a class outside the type's value form is 22023 where the typmod is resolved.
    for (sql, want) in [
        (
            "SELECT 'x'::cr(100)",
            "ERROR 22023: class rule for type cr returned class bool",
        ),
        (
            "SELECT 'x'::cr(101)",
            "ERROR 22023: class rule for type cr returned class bytes(0)",
        ),
        (
            "CREATE TABLE z (v cr(103)[])",
            "ERROR 22023: class rule for type cr returned class int16",
        ),
    ] {
        assert_eq!(run(&db, sql), want, "{sql}");
    }
    for sql in [
        "CREATE TABLE t (id i32 PRIMARY KEY, v cr(3), w cr(200), u cr)",
        "INSERT INTO t VALUES (1, 'abc', 'any length', 'free')",
    ] {
        assert_eq!(run(&db, sql), "", "{sql}");
    }
    // typmod_apply's result must fit the use's class: 22000 for a bytes(3) body of another width.
    for sql in [
        "INSERT INTO t (id, v) VALUES (2, 'ab')",
        "UPDATE t SET v = 'abcd'",
    ] {
        let got = run(&db, sql);
        assert!(
            got.starts_with("ERROR 22000: ")
                && got.contains("a value of host type cr must be 3 bytes"),
            "{sql}: got {got}"
        );
    }
    db.close().unwrap();

    // The same rule reads every use back.
    let db = open(&path, env(Some(cr_rule)));
    assert_eq!(run(&db, "SELECT v, w, u FROM t"), "abc|any length|free");
    db.close().unwrap();

    // A rule that names another class for a recorded typmod, or no rule at all, makes the type
    // unavailable for that handle (XX002 naming both layouts).
    let varbytes: fn(i32) -> HostClass = |_| HostClass::Varbytes;
    let bytes4: fn(i32) -> HostClass = |_| HostClass::Bytes(4);
    for (rule, want) in [
        (
            Some(varbytes),
            "written with layout bytes(3), but layout varbytes is registered",
        ),
        (
            None,
            "written with layout bytes(3), but layout varbytes is registered",
        ),
        (
            Some(bytes4),
            "written with layout bytes(3), but layout bytes(4) is registered",
        ),
    ] {
        let db = open(&path, env(rule));
        let got = run(&db, "SELECT v FROM t");
        assert!(
            got.starts_with("ERROR XX002: ") && got.contains(want),
            "got {got}, want XX002 {want:?}"
        );
        assert_eq!(run(&db, "SELECT id FROM t"), "1");
        db.close().unwrap();
    }
    let _ = std::fs::remove_file(&path);
}

/// A newly registered infix predicate wins in fresh SQL. The index still
/// matches through label's implicit cast to text and the built-in regex.
#[test]
fn pattern_operator_reopen_preserves_partial_index() {
    let path = tmp("pattern_operator.jed");
    let layouts = jed::hostext::layouts::register(Environment::builder()).unwrap();
    let db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                environment: layouts.clone().build(),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    for sql in [
        "CREATE TABLE rx (id i64 PRIMARY KEY, v label, n i64)",
        "CREATE UNIQUE INDEX rx_key ON rx(n) WHERE v ~ '^a'::text",
        "INSERT INTO rx VALUES (1,'abc',1)",
    ] {
        assert_eq!(run(&db, sql), "", "{sql}");
    }
    let matches = "SELECT id FROM rx WHERE v ~ '^a'::text";
    assert_eq!(run(&db, matches), "1");
    db.close().unwrap();

    let env = layouts
        .register_function(
            HostFunction::new(
                "label_never_matches",
                vec!["label", "text"],
                "bool",
                Box::new(|_ctx, _args| Ok(Value::Bool(false))),
            )
            .volatility(jed::Volatility::Immutable)
            .component_id("test/label_never_matches"),
        )
        .unwrap()
        .register_operator(jed::HostOperator::new(
            "~",
            "label_never_matches",
            "label",
            "text",
        ))
        .unwrap()
        .build();
    let db = open(&path, env);
    assert_eq!(run(&db, matches), "");
    let duplicate = "INSERT INTO rx VALUES (2,'abc',1)";
    assert_eq!(exec_state(&db, duplicate, &[]), "23505");
    assert_eq!(run(&db, "REINDEX INDEX rx_key"), "");
    assert_eq!(exec_state(&db, duplicate, &[]), "23505");
    assert_eq!(run(&db, matches), "");
    check_integrity(&db, &[]);
    db.close().unwrap();
    let _ = std::fs::remove_file(&path);
}
