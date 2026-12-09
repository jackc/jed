//! The cast registry and host casts between two built-in types (spec/design/layout-classes.md §13.9,
//! host-types.md §5.2): what the corpus (types/host_builtin_cast_jed.test) cannot express — the
//! registry equal to the engine over every pair of built-in scalar types, registered casts in the same
//! registry, the registration errors and their order, a built-in statement unchanged by registering
//! such casts, the persisted index and CHECK dependency across a reopen (an element-wise array cast's
//! too), the array cast's admission and attempt-safety, and the json types in host signatures. Mirrors
//! impl/go/cast_registry_test.go and impl/go/host_builtin_cast_test.go.

use jed::value::Value;
use jed::{
    CastContext, CreateOptions, Database, Decimal, Environment, HostFunction, MemoryOptions,
    OpenOptions, Outcome, ScalarType, Session, SessionOptions, Volatility,
};

use crate::cast_registry::preloaded_cast;
use crate::host_type::SigType;

/// Every built-in scalar type: the preloaded types the registry's preloaded entries name.
const BUILTIN_CAST_TYPES: &[&str] = &[
    "i16",
    "i32",
    "i64",
    "decimal",
    "f32",
    "f64",
    "boolean",
    "text",
    "bpchar",
    "bytea",
    "uuid",
    "timestamp",
    "timestamptz",
    "date",
    "time",
    "interval",
    "json",
    "jsonb",
    "jsonpath",
];

fn session(environment: Environment, stmts: &[&str]) -> Session {
    let mut s = Database::create_memory(MemoryOptions {
        environment,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default());
    for q in stmts {
        s.query_outcome(q, &[])
            .unwrap_or_else(|e| panic!("setup {q:?}: {}", e.message));
    }
    s
}

fn scalar(name: &str) -> ScalarType {
    ScalarType::from_name(name).unwrap_or_else(|| panic!("unknown type {name}"))
}

/// §13.9 item 3: over every ordered pair of built-in scalar types, the cast the engine admits in each
/// context is exactly the registry's preloaded entry. Explicit is CAST of a non-literal operand;
/// assignment is a store, by INSERT … SELECT and by UPDATE (both must agree); implicit is
/// unification, a CASE in either arm order whose result is the target (the conversion the implicit
/// sites make without a written cast). A jsonpath target has no column, so it has no store to probe;
/// casts.toml lists no assignment cast to it.
#[test]
fn cast_registry_matches_the_engine() {
    let mut cols = String::new();
    for n in BUILTIN_CAST_TYPES {
        if *n != "jsonpath" {
            cols.push_str(&format!(", c_{n} {n}"));
        }
    }
    let env = Environment::default();
    let mut s = session(
        env.clone(),
        &[&format!("CREATE TABLE t (id i32 PRIMARY KEY{cols})")],
    );
    let operand = |n: &str| {
        if n == "jsonpath" {
            "(c_text::jsonpath)".to_string()
        } else {
            format!("c_{n}")
        }
    };
    let hosts = &env.functions().hosts;
    let mut failures = Vec::new();
    for a in BUILTIN_CAST_TYPES {
        for b in BUILTIN_CAST_TYPES {
            if a == b {
                continue;
            }
            let (from, to) = (SigType::Scalar(scalar(a)), SigType::Scalar(scalar(b)));
            let entry = hosts.lookup_cast(&from, &to);
            if entry.is_some_and(|e| !e.preloaded()) {
                panic!("{a} -> {b}: a registered entry in an environment that registers none");
            }
            let bare = preloaded_cast(&from, &to);
            if bare.map(|e| e.context) != entry.map(|e| e.context) {
                failures.push(format!(
                    "{a} -> {b}: the environment's registry and the preloaded entries disagree"
                ));
            }
            let want = |ctx: CastContext| entry.is_some_and(|e| e.applies_in(ctx));
            let mut admits = |sql: &str| s.query_outcome(sql, &[]).is_ok();

            let explicit = admits(&format!("SELECT CAST({} AS {b}) FROM t", operand(a)));
            if explicit != want(CastContext::Explicit) {
                failures.push(format!(
                    "{a} -> {b} explicit: engine admits {explicit}, registry {}",
                    want(CastContext::Explicit)
                ));
            }
            if *b != "jsonpath" {
                let ins = admits(&format!(
                    "INSERT INTO t (id, c_{b}) SELECT 1, {} FROM t",
                    operand(a)
                ));
                let upd = admits(&format!("UPDATE t SET c_{b} = {}", operand(a)));
                let w = want(CastContext::Assignment);
                if ins != w || upd != w {
                    failures.push(format!(
                        "{a} -> {b} assignment: INSERT … SELECT {ins}, UPDATE {upd}, registry {w}"
                    ));
                }
            } else if want(CastContext::Assignment) {
                failures.push(format!(
                    "{a} -> jsonpath: an assignment entry to a type with no store"
                ));
            }
            let mut implicit = false;
            for q in [
                format!(
                    "SELECT CASE WHEN id = 1 THEN {} ELSE {} END FROM t",
                    operand(a),
                    operand(b)
                ),
                format!(
                    "SELECT CASE WHEN id = 1 THEN {} ELSE {} END FROM t",
                    operand(b),
                    operand(a)
                ),
            ] {
                if let Ok(out) = s.query_outcome(&q, &[])
                    && out.column_types()[0] == scalar(b).canonical_name()
                {
                    implicit = true;
                }
            }
            if implicit != want(CastContext::Implicit) {
                failures.push(format!(
                    "{a} -> {b} implicit: engine unifies {implicit}, registry {}",
                    want(CastContext::Implicit)
                ));
            }
        }
    }
    assert!(failures.is_empty(), "{}", failures.join("\n"));
}

/// A registered cast is an entry of the same registry, beside the preloaded ones, and a registered
/// cast between two built-in types marks its target for the explicit cast's probe.
#[test]
fn cast_registry_holds_registered_casts() {
    let env = Environment::builder()
        .register_function(HostFunction::new(
            "b2d",
            vec!["bool"],
            "decimal",
            Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| {
                Ok(Value::Decimal(Decimal::from_i64(0)))
            }),
        ))
        .unwrap()
        .register_cast("boolean", "numeric", "b2d", CastContext::Explicit)
        .unwrap()
        .build();
    let reg = env.functions();
    let e = reg
        .hosts
        .lookup_cast(
            &SigType::Scalar(ScalarType::Bool),
            &SigType::Scalar(ScalarType::Decimal),
        )
        .expect("boolean -> decimal");
    let hc = e.host.expect("a registered entry");
    assert_eq!(e.context, CastContext::Explicit);
    assert_eq!(reg.function(hc.func).name, "b2d");
    let p = reg
        .hosts
        .lookup_cast(
            &SigType::Scalar(ScalarType::Int16),
            &SigType::Scalar(ScalarType::Int32),
        )
        .expect("i16 -> i32");
    assert!(p.preloaded() && p.context == CastContext::Implicit);
    assert!(reg.hosts.casts_builtin_into(ScalarType::Decimal));
    assert!(!reg.hosts.casts_builtin_into(ScalarType::Bool));
    assert!(
        !Environment::default()
            .functions()
            .hosts
            .casts_between_builtins()
    );
}

/// boolean → decimal (true 1, false 0), as the layouts extension's bool_to_decimal.
fn bool_to_decimal(component: &str, version: u32) -> HostFunction {
    HostFunction::new(
        "bool_to_decimal",
        vec!["bool"],
        "decimal",
        Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
            Ok(Value::Decimal(Decimal::from_i64(i64::from(matches!(
                a[0],
                Value::Bool(true)
            )))))
        }),
    )
    .volatility(Volatility::Immutable)
    .component_id(component)
    .semantic_version(version)
}

/// i16 → boolean (nonzero true), as the layouts extension's i16_to_bool.
fn i16_to_bool() -> HostFunction {
    HostFunction::new(
        "i16_to_bool",
        vec!["i16"],
        "bool",
        Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
            Ok(Value::Bool(!matches!(a[0], Value::Int(0))))
        }),
    )
    .volatility(Volatility::Immutable)
    .component_id("test/i16_to_bool")
}

/// The two casts between built-in types: boolean → decimal explicit (when `with_bool_cast`) and
/// i16 → boolean assignment. `version` is bool_to_decimal's semantic version.
fn builtin_cast_env(with_bool_cast: bool, version: u32) -> Environment {
    let mut b = Environment::builder()
        .register_function(bool_to_decimal("test/bool_to_decimal", version))
        .unwrap()
        .register_function(i16_to_bool())
        .unwrap();
    if with_bool_cast {
        b = b
            .register_cast(
                "boolean",
                "decimal",
                "bool_to_decimal",
                CastContext::Explicit,
            )
            .unwrap();
    }
    b.register_cast("i16", "boolean", "i16_to_bool", CastContext::Assignment)
        .unwrap()
        .build()
}

#[test]
fn register_builtin_cast_errors() {
    let ident = || Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| Ok(a[0].clone()));
    let mut b = Environment::builder();
    for (name, arg, result) in [
        ("i16_i32", "i16", "i32"),
        ("bool_dec", "bool", "decimal"),
        ("i16_bool", "i16", "bool"),
        ("i32_i32", "i32", "i32"),
        ("date_i64", "date", "i64"),
        ("uuid_i64", "uuid", "i64"),
        ("jsonb_json", "jsonb", "json"),
    ] {
        b = b
            .register_function(HostFunction::new(name, vec![arg], result, ident()))
            .unwrap();
    }
    use CastContext::{Assignment, Explicit, Implicit};
    for (src, dst, func, ctx, want) in [
        // The order is 42704, 42P17, 42883, 42710, then 0A000 (layout-classes.md §13.9 item 4).
        ("nope", "decimal", "bool_dec", Implicit, "42704"),
        ("boolean", "nope", "missing", Implicit, "42704"),
        ("i32", "int4", "missing", Implicit, "42P17"),
        ("i32", "i32", "i32_i32", Explicit, "42P17"),
        ("i16", "i32", "missing", Implicit, "42883"),
        ("boolean", "decimal", "missing", Implicit, "42883"),
        ("boolean", "decimal", "i16_bool", Explicit, "42883"),
        // A pair with a preloaded entry, in every context: 42710 before the implicit 0A000.
        ("i16", "i32", "i16_i32", Implicit, "42710"),
        ("i16", "i32", "i16_i32", Assignment, "42710"),
        ("smallint", "integer", "i16_i32", Explicit, "42710"),
        ("jsonb", "json", "jsonb_json", Explicit, "42710"),
        // A pair with none: implicit is 0A000, explicit and assignment are accepted.
        ("boolean", "decimal", "bool_dec", Implicit, "0A000"),
        ("date", "i64", "date_i64", Implicit, "0A000"),
        ("uuid", "i64", "uuid_i64", Implicit, "0A000"),
        ("boolean", "decimal", "bool_dec", Explicit, ""),
        ("i16", "boolean", "i16_bool", Assignment, ""),
        ("uuid", "i64", "uuid_i64", Explicit, ""),
        // A registered pair, in any context and spelling: 42710.
        ("boolean", "numeric", "bool_dec", Assignment, "42710"),
        ("bool", "decimal", "bool_dec", Implicit, "42710"),
        ("int2", "bool", "i16_bool", Explicit, "42710"),
    ] {
        let r = b.clone().register_cast(src, dst, func, ctx);
        let got = r
            .as_ref()
            .err()
            .map_or(String::new(), |e| e.code().to_string());
        assert_eq!(got, want, "register_cast({src}, {dst}, {func}, {ctx:?})");
        if let Ok(next) = r {
            b = next;
        }
    }
}

/// A statement's rows, column types and cost, or its error.
type StatementResult = Result<(String, Vec<String>, i64), String>;

/// §13.9 item 6: with casts between built-in types registered (into decimal and boolean, the targets
/// the explicit cast's probe runs for), every statement over built-in types gives the same rows,
/// column types, error, EXPLAIN and cost as without them, apart from the statements a new cast makes
/// succeed.
#[test]
fn builtin_casts_leave_builtin_statements_unchanged() {
    let setup = [
        "CREATE TABLE t (id i32 PRIMARY KEY, i i64, s i16, x text, d decimal(6,2), b boolean, f f64, ia i32[])",
        "INSERT INTO t VALUES (1, 5, 3, '2.5', 1.25, true, 0.5, '{1,0}'), (2, -7, 0, 't', NULL, false, NULL, NULL), (3, NULL, NULL, NULL, NULL, NULL, NULL, '{}')",
    ];
    let stmts = [
        "SELECT CAST(i AS decimal), i::numeric(8,3), s::decimal, d::decimal(4,1), f::decimal FROM t ORDER BY id",
        "SELECT x::decimal FROM t WHERE id = 1",
        "SELECT x::boolean FROM t WHERE id = 2",
        "SELECT CAST(i::i32 AS boolean), (id::i32)::boolean, b::boolean FROM t ORDER BY id",
        "SELECT 5::boolean, '1.5'::decimal, 7::decimal(4,1), NULL::boolean, (1 + 2)::decimal",
        "SELECT CAST(sum(i) AS decimal), CAST(count(*) AS decimal(6,1)) FROM t",
        "SELECT (SELECT max(i) FROM t)::decimal, (SELECT max(id) FROM t)::boolean",
        "SELECT CAST(i AS decimal) OVER () FROM t",
        "SELECT sum(i)::decimal OVER (ORDER BY id) FROM t ORDER BY id",
        "SELECT ia::decimal[], ia::boolean[] FROM t ORDER BY id",
        "SELECT b::decimal FROM t",
        "SELECT s::boolean FROM t",
        "SELECT b::i16 FROM t",
        "SELECT b = s FROM t",
        "SELECT CASE WHEN id = 1 THEN s ELSE b END FROM t",
        "SELECT COALESCE(b, s) FROM t",
        "INSERT INTO t (id, b) SELECT 9, i FROM t WHERE id = 1",
        "INSERT INTO t (id, b) VALUES (9, 1)",
        "UPDATE t SET d = i WHERE id = 1",
        "UPDATE t SET d = b WHERE id = 1",
        "EXPLAIN SELECT CAST(i AS decimal), s::decimal(5,1), x::boolean FROM t WHERE id = 1",
        "EXPLAIN (VERBOSE, COSTS FALSE) SELECT CAST(i AS decimal), s::decimal(5,1), x::boolean, ia::decimal[] FROM t WHERE i::decimal > 1",
    ];
    let run = |env: Environment| -> Vec<StatementResult> {
        let mut s = session(env, &setup);
        stmts
            .iter()
            .map(|q| match s.query_outcome(q, &[]) {
                Err(e) => Err(format!("{}: {}", e.code(), e.message)),
                Ok(o) => {
                    let rows = match &o {
                        Outcome::Query { rows, .. } => format!("{rows:?}"),
                        Outcome::Statement { .. } => String::new(),
                    };
                    Ok((rows, o.column_types().to_vec(), o.cost()))
                }
            })
            .collect()
    };
    let base = run(Environment::default());
    let with = run(builtin_cast_env(true, 1));
    // The statements a registered cast makes succeed.
    let newly_ok = ["SELECT b::decimal FROM t", "SELECT s::boolean FROM t"];
    for (i, q) in stmts.iter().enumerate() {
        if newly_ok.contains(q) {
            assert!(
                base[i].is_err() && with[i].is_ok(),
                "{q}: without the casts {:?}, with them {:?}; want an error, then success",
                base[i],
                with[i]
            );
            continue;
        }
        assert_eq!(
            base[i], with[i],
            "{q}: without the casts (left), with them (right)"
        );
    }
}

fn tmp(name: &str) -> std::path::PathBuf {
    let path = std::path::PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("host_builtin_cast_{}_{name}", std::process::id()));
    let _ = std::fs::remove_file(&path);
    path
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

fn ids(db: &mut Database, sql: &str) -> Vec<Value> {
    db.query(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message))
        .map(|r| r.unwrap().into_iter().next().unwrap())
        .collect()
}

fn code_of(r: jed::Result<Outcome>) -> String {
    match r {
        Ok(_) => String::new(),
        Err(e) => e.code().to_string(),
    }
}

/// A cast between built-in types in a persisted index expression records its function as a
/// dependency (extensibility.md §8.1), exactly as a call does. On reopen with the same registration
/// the index is used and maintained; with the function at another version a write is refused
/// (XX002); with the cast no longer registered the expression no longer resolves, so a write that
/// would maintain the index is refused with the cast's 42804, while a read that does not name it
/// works.
#[test]
fn builtin_cast_index_dependency() {
    let path = tmp("index.jed");
    {
        let mut db = Database::create(
            &path,
            CreateOptions {
                open: OpenOptions {
                    skip_fsync: true,
                    environment: builtin_cast_env(true, 1),
                    ..Default::default()
                },
                ..Default::default()
            },
        )
        .unwrap();
        for q in [
            "CREATE TABLE t (id i64 PRIMARY KEY, b boolean)",
            "INSERT INTO t VALUES (1, true), (2, false)",
            "CREATE INDEX t_bd ON t ((b::decimal))",
        ] {
            db.query_outcome(q, &[])
                .unwrap_or_else(|e| panic!("setup {q:?}: {}", e.message));
        }
    }

    let mut db = open_file(&path, builtin_cast_env(true, 1));
    assert_eq!(
        ids(&mut db, "SELECT id FROM t WHERE b::decimal = 1"),
        vec![Value::Int(1)],
        "matching reopen read"
    );
    db.query_outcome("INSERT INTO t VALUES (3, true)", &[])
        .expect("a write maintaining the index");
    assert_eq!(
        ids(&mut db, "SELECT id FROM t WHERE b::decimal = 1 ORDER BY id"),
        vec![Value::Int(1), Value::Int(3)],
        "after insert"
    );
    drop(db);

    // The dependency is the function's identity: another version makes the index stale.
    let mut db = open_file(&path, builtin_cast_env(true, 2));
    assert_eq!(
        ids(&mut db, "SELECT id FROM t WHERE b::decimal = 1 ORDER BY id"),
        vec![Value::Int(1), Value::Int(3)],
        "version-bumped read"
    );
    assert_eq!(
        code_of(db.query_outcome("INSERT INTO t VALUES (4, true)", &[])),
        "XX002",
        "write over a version-bumped cast dependency"
    );
    drop(db);

    // The function still registered but not the cast, and then no extension at all.
    for env in [builtin_cast_env(false, 1), Environment::default()] {
        let mut db = open_file(&path, env);
        assert_eq!(
            ids(&mut db, "SELECT id FROM t ORDER BY id"),
            vec![Value::Int(1), Value::Int(2), Value::Int(3)],
            "plain read without the cast"
        );
        assert_eq!(
            code_of(db.query_outcome("INSERT INTO t VALUES (4, true)", &[])),
            "42804",
            "write needing the unregistered cast"
        );
    }
    let _ = std::fs::remove_file(&path);
    let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));
}

/// A bare literal in a store is typed as that store types it without the cast (layout-classes.md
/// §13.9 item 5). With an i64 → boolean assignment cast registered, an integer literal in an INSERT …
/// VALUES slot or a DEFAULT still adapts to the boolean column (42804), while in UPDATE … SET, ON
/// CONFLICT DO UPDATE, MERGE … UPDATE and an INSERT … SELECT list it is an i64 expression and stores
/// through the cast. Without the cast every one is 42804.
#[test]
fn builtin_cast_literal_stores() {
    let with_cast = Environment::builder()
        .register_function(
            HostFunction::new(
                "i64_to_bool",
                vec!["i64"],
                "bool",
                Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                    Ok(Value::Bool(!matches!(a[0], Value::Int(0))))
                }),
            )
            .volatility(Volatility::Immutable)
            .component_id("test/i64_to_bool"),
        )
        .unwrap()
        .register_cast("i64", "boolean", "i64_to_bool", CastContext::Assignment)
        .unwrap()
        .build();
    // Each statement, and whether it stores through the cast when the cast is registered.
    let stmts = [
        ("INSERT INTO t (id, b) VALUES (9, 0)", false),
        ("CREATE TABLE u (id i32, b boolean DEFAULT 0)", false),
        ("ALTER TABLE t ADD COLUMN c boolean DEFAULT 0", false),
        ("INSERT INTO t (id, b) VALUES (10, 0 + 0)", true),
        ("INSERT INTO t (id, b) SELECT 11, 0", true),
        ("UPDATE t SET b = 0 WHERE id = 1", true),
        (
            "INSERT INTO t (id, b) VALUES (1, true) ON CONFLICT (id) DO UPDATE SET b = 0",
            true,
        ),
        (
            "MERGE INTO t USING (SELECT 1 AS k) s ON t.id = s.k WHEN MATCHED THEN UPDATE SET b = 0",
            true,
        ),
    ];
    for (env, registered) in [(Environment::default(), false), (with_cast, true)] {
        for (sql, stores_with) in stmts {
            let mut s = session(
                env.clone(),
                &[
                    "CREATE TABLE t (id i32 PRIMARY KEY, b boolean)",
                    "INSERT INTO t VALUES (1, true)",
                ],
            );
            let got = code_of(s.query_outcome(sql, &[]));
            let want = if registered && stores_with {
                ""
            } else {
                "42804"
            };
            assert_eq!(got, want, "{sql} (cast registered: {registered})");
        }
    }
}

/// An element-wise array cast through a registered cast's function calls the function on every
/// element, so a persisted index expression or CHECK holding one records the function as a
/// dependency, as a call does (host-types.md §5.2) — [`builtin_cast_index_dependency`] over
/// boolean[] → decimal[]. On reopen with the same registration the index and the check are used and
/// maintained; with the function at another version a write is refused (XX002); with the cast no
/// longer registered the expression no longer resolves, so a write that needs it is refused with the
/// array cast's 42804, while a read that does not name it works.
#[test]
fn builtin_cast_array_element_dependency() {
    for (name, ddl) in [
        ("index", "CREATE INDEX t_bd ON t ((ba::decimal[]))"),
        (
            "check",
            "ALTER TABLE t ADD CONSTRAINT first_true CHECK ((ba::decimal[])[1] = 1)",
        ),
    ] {
        let path = tmp(&format!("array_{name}.jed"));
        {
            let mut db = Database::create(
                &path,
                CreateOptions {
                    open: OpenOptions {
                        skip_fsync: true,
                        environment: builtin_cast_env(true, 1),
                        ..Default::default()
                    },
                    ..Default::default()
                },
            )
            .unwrap();
            for q in [
                "CREATE TABLE t (id i64 PRIMARY KEY, ba boolean[])",
                "INSERT INTO t VALUES (1, '{t,f}'), (2, '{t}')",
                ddl,
            ] {
                db.query_outcome(q, &[])
                    .unwrap_or_else(|e| panic!("{name}: setup {q:?}: {}", e.message));
            }
        }

        let mut db = open_file(&path, builtin_cast_env(true, 1));
        db.query_outcome("INSERT INTO t VALUES (3, '{t,t}')", &[])
            .unwrap_or_else(|e| panic!("{name}: a write maintaining it: {}", e.message));
        assert_eq!(
            ids(&mut db, "SELECT id FROM t WHERE ba::decimal[] = '{1,1}'"),
            vec![Value::Int(3)],
            "{name}: matching reopen read"
        );
        drop(db);

        // The dependency is the function's identity: another version makes the index or the check
        // stale.
        let mut db = open_file(&path, builtin_cast_env(true, 2));
        assert_eq!(
            code_of(db.query_outcome("INSERT INTO t VALUES (4, '{t}')", &[])),
            "XX002",
            "{name}: write over a version-bumped dependency"
        );
        assert_eq!(
            ids(&mut db, "SELECT id FROM t ORDER BY id"),
            vec![Value::Int(1), Value::Int(2), Value::Int(3)],
            "{name}: version-bumped read"
        );
        drop(db);

        // The function still registered but not the cast, and then no extension at all.
        for env in [builtin_cast_env(false, 1), Environment::default()] {
            let mut db = open_file(&path, env);
            assert_eq!(
                ids(&mut db, "SELECT id FROM t ORDER BY id"),
                vec![Value::Int(1), Value::Int(2), Value::Int(3)],
                "{name}: plain read without the cast"
            );
            assert_eq!(
                code_of(db.query_outcome("INSERT INTO t VALUES (4, '{t}')", &[])),
                "42804",
                "{name}: write needing the unregistered cast"
            );
        }
        let _ = std::fs::remove_file(&path);
        let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));
    }
}

/// The admission rules a call meets apply to an element-wise array cast's function (host-types.md
/// §5.2): an index expression needs it IMMUTABLE (42P17), a CHECK or an index needs its component
/// identity (42P17), and a stored generated column refuses it as it refuses a host call (0A000).
#[test]
fn builtin_cast_array_element_admission() {
    let env = |f: HostFunction| {
        Environment::builder()
            .register_function(f)
            .unwrap()
            .register_cast(
                "boolean",
                "decimal",
                "bool_to_decimal",
                CastContext::Explicit,
            )
            .unwrap()
            .build()
    };
    let kernel = || {
        Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
            Ok(Value::Decimal(Decimal::from_i64(i64::from(matches!(
                a[0],
                Value::Bool(true)
            )))))
        })
    };
    let volatile = env(
        HostFunction::new("bool_to_decimal", vec!["bool"], "decimal", kernel())
            .component_id("test/bool_to_decimal"),
    );
    let unversioned = env(
        HostFunction::new("bool_to_decimal", vec!["bool"], "decimal", kernel())
            .volatility(Volatility::Immutable),
    );
    let setup = ["CREATE TABLE t (id i64 PRIMARY KEY, b boolean, ba boolean[])"];
    let mut s = session(volatile, &setup);
    for (sql, want) in [
        ("CREATE INDEX t_bd ON t ((ba::decimal[]))", "42P17"),
        // The scalar form, for comparison.
        ("CREATE INDEX t_bd ON t ((b::decimal))", "42P17"),
        // A CHECK has no volatility gate: a versioned VOLATILE function is admitted.
        (
            "ALTER TABLE t ADD CONSTRAINT c CHECK ((ba::decimal[])[1] = 1)",
            "",
        ),
    ] {
        assert_eq!(code_of(s.query_outcome(sql, &[])), want, "volatile: {sql}");
    }
    let mut s = session(unversioned, &setup);
    for sql in [
        "CREATE INDEX t_bd ON t ((ba::decimal[]))",
        "ALTER TABLE t ADD CONSTRAINT c CHECK ((ba::decimal[])[1] = 1)",
    ] {
        assert_eq!(
            code_of(s.query_outcome(sql, &[])),
            "42P17",
            "unversioned: {sql}"
        );
    }
    let mut s = session(builtin_cast_env(true, 1), &setup);
    for sql in [
        "ALTER TABLE t ADD COLUMN g decimal[] GENERATED ALWAYS AS (ba::decimal[]) STORED",
        "ALTER TABLE t ADD COLUMN g decimal GENERATED ALWAYS AS (b::decimal) STORED",
    ] {
        assert_eq!(code_of(s.query_outcome(sql, &[])), "0A000", "{sql}");
    }
}

/// An uncorrelated subquery whose body casts through a registered cast's function — element by
/// element or as the scalar cast — is attempt-safe exactly when that function is not volatile
/// (cost.md §6.1, builtin-registration.md §3.3 item 4): a volatile function's effect could not be
/// taken back by a discarded columnar attempt; a non-volatile one's is only wasted work.
#[test]
fn builtin_cast_array_element_attempt() {
    use crate::executor::{QueryPlan, RExpr};
    let volatile_env = Environment::builder()
        .register_function(HostFunction::new(
            "bool_to_decimal",
            vec!["bool"],
            "decimal",
            Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| {
                Ok(Value::Decimal(Decimal::from_i64(0)))
            }),
        ))
        .unwrap()
        .register_cast(
            "boolean",
            "decimal",
            "bool_to_decimal",
            CastContext::Explicit,
        )
        .unwrap()
        .build();
    // The attempt-safety of the first subquery node in a resolved expression.
    fn find(e: &RExpr) -> Option<bool> {
        match e {
            RExpr::Subquery { attempt_safe, .. } => Some(*attempt_safe),
            RExpr::InitPlan { slot, .. } => Some(slot.attempt_safe),
            _ => crate::executor::estimator_expression_children(e)
                .into_iter()
                .find_map(find),
        }
    }
    for (env, volatile) in [(builtin_cast_env(true, 1), false), (volatile_env, true)] {
        let mut db = crate::Engine::new();
        db.set_environment(env);
        for q in [
            "CREATE TABLE t (id i64 PRIMARY KEY, b boolean, ba boolean[])",
            "INSERT INTO t VALUES (1, true, '{t,f}')",
        ] {
            crate::execute(&mut db, q).unwrap_or_else(|e| panic!("setup {q:?}: {}", e.message));
        }
        for (sql, safe) in [
            ("SELECT (SELECT ba FROM t WHERE id = 1)", true),
            ("SELECT (SELECT b::decimal FROM t WHERE id = 1)", !volatile),
            (
                "SELECT (SELECT ba::decimal[] FROM t WHERE id = 1)",
                !volatile,
            ),
            ("SELECT (SELECT ba::text[] FROM t WHERE id = 1)", true),
        ] {
            let stmt = crate::parser::Parser::parse_sql(sql).unwrap();
            let plan = db
                .plan_explain_inner(&stmt)
                .unwrap_or_else(|e| panic!("{sql}: {}", e.message));
            let QueryPlan::Select(sel) = plan else {
                panic!("{sql}: not a SELECT plan");
            };
            let got = sel.projections.iter().find_map(find);
            assert_eq!(
                got,
                Some(safe),
                "{sql} (volatile {volatile}): the subquery's attempt_safe"
            );
        }
    }
}

/// json, jsonb and jsonpath are preloaded types, so a host function may return one and a host
/// operator or aggregate may take one (host-types.md §2.2): the corpus's layouts functions
/// (types/host_json_args_jed.test) take them as arguments; here the other sites. Mirrors impl/go
/// TestHostJSONFamilySignatures.
#[test]
fn host_json_family_signatures() {
    let mut b = Environment::builder();
    for f in [
        HostFunction::new(
            "mk_jsonb",
            vec!["i64"],
            "jsonb",
            Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| {
                Ok(Value::Jsonb(crate::json::jsonb_in(
                    r#"{"a": 1, "b": [1, 2]}"#,
                )?))
            }),
        ),
        HostFunction::new(
            "mk_json",
            vec!["i64"],
            "json",
            Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| {
                Ok(Value::Json(r#"{"a":  1}"#.into()))
            }),
        ),
        HostFunction::new(
            "mk_path",
            vec!["i64"],
            "jsonpath",
            Box::new(|_ctx: &mut jed::HostContext<'_>, _: &[Value]| {
                Ok(Value::JsonPath(r#"$."a""#.into()))
            }),
        ),
        HostFunction::new(
            "jb_plus",
            vec!["jsonb", "i64"],
            "i64",
            Box::new(|_ctx: &mut jed::HostContext<'_>, a: &[Value]| {
                let n = match &a[0] {
                    Value::Jsonb(crate::json::JsonNode::Array(elems)) => elems.len(),
                    _ => 0,
                };
                let Value::Int(k) = a[1] else {
                    unreachable!("an i64 argument")
                };
                Ok(Value::Int(i64::try_from(n).unwrap() + k))
            }),
        ),
    ] {
        b = b
            .register_function(f.volatility(Volatility::Immutable))
            .unwrap();
    }
    let b = b
        .register_operator(jed::HostOperator::new("+", "jb_plus", "jsonb", "i64"))
        .unwrap()
        .register_aggregate(
            jed::HostAggregate::new(
                "jb_count",
                vec!["jsonb"],
                "i64",
                "i64",
                Box::new(|_ctx: &mut jed::HostContext<'_>, st: &Value, _: &[Value]| {
                    let Value::Int(n) = st else {
                        unreachable!("an i64 state")
                    };
                    Ok(Value::Int(n + 1))
                }),
            )
            .initial(Value::Int(0)),
        )
        .unwrap();
    let mut s = session(
        b.build(),
        &[
            "CREATE TABLE j (id i64 PRIMARY KEY, b jsonb, a json)",
            "INSERT INTO j VALUES (1, '[1, 2]', '[3]'), (2, '{}', NULL)",
        ],
    );
    let mut rows = |sql: &str| -> Vec<Vec<String>> {
        match s.query_outcome(sql, &[]) {
            Ok(Outcome::Query { rows, .. }) => rows
                .iter()
                .map(|r| r.iter().map(Value::render).collect())
                .collect(),
            Ok(Outcome::Statement { .. }) => Vec::new(),
            Err(e) => panic!("{sql}: {}: {}", e.code(), e.message),
        }
    };
    for (sql, want) in [
        (
            "SELECT mk_jsonb(1) -> 'b', jsonb_typeof(mk_jsonb(1))",
            vec![vec!["[1, 2]", "object"]],
        ),
        (
            "SELECT mk_json(1), mk_json(1) -> 'a'",
            vec![vec![r#"{"a":  1}"#, "1"]],
        ),
        (
            r#"SELECT jsonb_path_query_first('{"a": 2}', mk_path(1))"#,
            vec![vec!["2"]],
        ),
        (
            "SELECT b + 1 FROM j ORDER BY id",
            vec![vec!["3"], vec!["1"]],
        ),
        ("SELECT '[7]' + 1, '[7]'::jsonb + 2", vec![vec!["2", "3"]]),
        (
            "SELECT jb_count(b), jb_count(a::jsonb), jb_count('[1]') FROM j",
            vec![vec!["2", "1", "2"]],
        ),
    ] {
        assert_eq!(rows(sql), want, "{sql}");
    }
    rows("INSERT INTO j SELECT 3, mk_jsonb(1), mk_json(1)");
    assert_eq!(
        rows("SELECT b, a FROM j WHERE id = 3"),
        vec![vec![r#"{"a": 1, "b": [1, 2]}"#, r#"{"a":  1}"#]],
        "stored host results"
    );
}
