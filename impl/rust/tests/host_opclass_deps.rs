//! Host GiST opclass dependencies (spec/design/builtin-registration.md §7 step 7c, format v86): the
//! parts the corpus cannot reach (CLAUDE.md §7) — a file reopened under another registry. A GiST
//! index keying an integer-class type's opclass records the opclass's name, component and version;
//! the same registration reads and writes through it, while another name, component or version makes
//! the index stale: reads skip it (same rows, a full scan), a write that maintains it is XX002,
//! integrityCheck skips it, and REINDEX rebuilds it under the current routines and records them. The
//! SQL behavior is spec/conformance/suites/types/host_int_gist_opclass_jed.test. Mirrors Go's
//! host_opclass_deps_test.go one-for-one.

use std::sync::{Arc, Mutex};

use jed::integrity_kinds as kinds;
use jed::value::Value;
use jed::{
    Database, Environment, HostFunction, HostGistOpclass, HostGistOperator, HostIntClass,
    HostOperator, HostType, IntegrityCheckOptions, IntegrityLevel, Outcome, Volatility,
};

use super::host_functions::{create_file, ids, open_file, remove_db, want_host_code, want_host_ok};

const BAND_COMPONENT: &str = "com.example/band";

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

fn band_floor(v: i64) -> i64 {
    v.div_euclid(10)
}

/// Register band (an int64-class type, component [`BAND_COMPONENT`] v1) with the operator
/// `band ~= i64` (floor(v / 10) = q) and its GiST opclass `name` at `op_component`/`op_version`
/// ("" and 0: the type's own identity).
fn band_env(name: &str, op_component: &str, op_version: u32) -> Environment {
    versioned_band_env(name, op_component, op_version, 1)
}

fn versioned_band_env(
    name: &str,
    op_component: &str,
    op_version: u32,
    type_version: u32,
) -> Environment {
    let key = |k: &[u8]| -> i64 {
        let mut b = [0u8; 8];
        b.copy_from_slice(&k[..8]);
        (u64::from_be_bytes(b) ^ (1 << 63)) as i64
    };
    Environment::builder()
        .register_type(
            HostType::new_int(
                "band",
                BAND_COMPONENT,
                HostIntClass::Int64,
                |s: &str| {
                    s.parse::<i64>().map_err(|_| {
                        jed::EngineError::new(jed::SqlState::InvalidTextRepresentation, "bad band")
                    })
                },
                |v: i64| v.to_string(),
            )
            .with_version(type_version),
        )
        .unwrap()
        .register_function(
            HostFunction::new(
                "band_has",
                vec!["band", "i64"],
                "boolean",
                Box::new(|_ctx, args: &[Value]| {
                    Ok(Value::Bool(
                        band_floor(int_of(&args[0])) == int_of(&args[1]),
                    ))
                }),
            )
            .volatility(Volatility::Immutable)
            .component_id(BAND_COMPONENT),
        )
        .unwrap()
        .register_operator(HostOperator::new("~=", "band_has", "band", "i64"))
        .unwrap()
        .register_gist_opclass(
            "band",
            HostGistOpclass {
                predicate_bounds: Vec::new(),
                ordering: Vec::new(),
                name: name.to_string(),
                operators: vec![HostGistOperator {
                    symbol: "~=".to_string(),
                    right: "i64".to_string(),
                }],
                leaf_key: Some(Arc::new(|k: &[u8]| [k, k].concat())),
                union: Some(Arc::new(|a: &[u8], c: &[u8]| {
                    [(&a[..8]).min(&c[..8]), (&a[8..]).max(&c[8..])].concat()
                })),
                canonical_union: false,
                consistent: Some(Arc::new(move |bound: &[u8], _: &str, q: &Value| {
                    let q = int_of(q);
                    band_floor(key(&bound[..8])) <= q && q <= band_floor(key(&bound[8..]))
                })),
                component_id: op_component.to_string(),
                version: op_version,
            },
        )
        .unwrap()
        .build()
}

/// Write a table b over band with a GiST index b_v, rows 1–3 and filler 100 … 399.
fn create_band_file(path: &std::path::Path) {
    create_file(
        path,
        band_env("band_ops", "", 0),
        &[
            "CREATE TABLE b (id i64 PRIMARY KEY, v band)",
            "INSERT INTO b VALUES (1, '12'), (2, '-3'), (3, '19')",
            "INSERT INTO b SELECT i, (i * 7)::text::band FROM generate_series(100, 399) AS s(i)",
            "CREATE INDEX b_v ON b USING gist (v)",
        ],
    );
}

/// EXPLAIN's text for `sql`.
fn band_plan(db: &mut Database, sql: &str) -> String {
    match db
        .query_outcome(&format!("EXPLAIN {sql}"), &[])
        .unwrap_or_else(|e| panic!("EXPLAIN {sql:?}: {}", e.message))
    {
        Outcome::Query { rows, .. } => rows
            .iter()
            .flat_map(|r| r.iter().map(|v| v.render() + " "))
            .collect(),
        Outcome::Statement { .. } => panic!("EXPLAIN returned no rows"),
    }
}

fn ints(db: &mut Database, sql: &str) -> Vec<i64> {
    ids(db, sql).iter().map(int_of).collect()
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

const BAND_QUERY: &str = "SELECT id FROM b WHERE v ~= 1 ORDER BY id";

fn equality_class(name: &str, version: u32) -> HostGistOpclass {
    HostGistOpclass {
        predicate_bounds: Vec::new(),
        ordering: Vec::new(),
        name: name.to_string(),
        component_id: String::new(),
        version,
        operators: vec![HostGistOperator {
            symbol: "=".into(),
            right: "band".into(),
        }],
        leaf_key: Some(Arc::new(move |k| [&[version as u8][..], k].concat())),
        union: Some(Arc::new(|_, _| vec![0])),
        canonical_union: false,
        consistent: Some(Arc::new(move |k, _, _| {
            assert!(k == [0] || k[0] == version as u8);
            true
        })),
    }
}

#[test]
fn predicate_registration_and_prepare() {
    let function = |name, strict, volatility| {
        HostFunction::new(
            name,
            vec!["i64", "band", "f64"],
            "boolean",
            Box::new(|_, args| {
                assert!(matches!(args[2], Value::Float64(_)));
                Ok(Value::Bool(int_of(&args[0]) == int_of(&args[1])))
            }),
        )
        .strict(strict)
        .volatility(volatility)
    };
    let b = band_env("band_ops", "", 1)
        .to_builder()
        .register_function(function("probe", true, Volatility::Immutable))
        .unwrap()
        .register_function(function("non_strict", false, Volatility::Immutable))
        .unwrap()
        .register_function(function("unstable", true, Volatility::Stable))
        .unwrap()
        .component("other", |b| {
            b.register_function(function("foreign_probe", true, Volatility::Immutable))
        })
        .unwrap();
    let calls = Arc::new(Mutex::new(0));
    let count = calls.clone();
    let pred = jed::HostGistPredicate {
        name: "probe".into(),
        args: vec!["i64".into(), "band".into(), "f64".into()],
        indexed_args: vec![1],
        prepare: Arc::new(move |pos, args| {
            assert_eq!(pos, 1);
            assert!(matches!(args, [Value::Int(13), Value::Float64(1.0)]));
            *count.lock().unwrap() += 1;
            None // Admit all candidates. The exact call still filters them.
        }),
    };
    let register = |predicates| {
        let mut op = equality_class("probe_ops", 1);
        op.predicate_bounds = predicates;
        b.clone().register_named_gist_opclass("band", op)
    };
    let code = |result: jed::Result<jed::EnvironmentBuilder>| result.err().unwrap().code();
    for (name, want) in [
        ("missing", "42883"),
        ("foreign_probe", "42501"),
        ("non_strict", "22023"),
        ("unstable", "22023"),
    ] {
        let mut p = pred.clone();
        p.name = name.into();
        assert_eq!(code(register(vec![p])), want);
    }
    for positions in [vec![], vec![0], vec![1, 1], vec![3]] {
        let mut p = pred.clone();
        p.indexed_args = positions;
        assert_eq!(code(register(vec![p])), "22023");
    }
    assert_eq!(code(register(vec![pred.clone(), pred.clone()])), "22023");
    let mut db = Database::create_memory(jed::MemoryOptions {
        environment: register(vec![pred]).unwrap().build().to_builder().build(),
        ..Default::default()
    })
    .unwrap();
    want_host_ok(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, v band)");
    want_host_ok(
        &mut db,
        "INSERT INTO t SELECT i, i::text::band FROM generate_series(1, 600) i",
    );
    want_host_ok(&mut db, "CREATE INDEX ix ON t USING gist(v probe_ops)");
    assert_eq!(
        ints(&mut db, "SELECT id FROM t WHERE probe(13, v, 1::f32)"),
        [13]
    );
    assert!(ints(&mut db, "SELECT id FROM t WHERE probe(13, v, NULL::f64)").is_empty());
    assert_eq!(*calls.lock().unwrap(), 1);
}

#[test]
fn ordering_registration_and_prepare() {
    let function = |name, strict, volatility| {
        HostFunction::new(
            name,
            vec!["band", "f64"],
            "f64",
            Box::new(|_, args| {
                let Value::Float64(q) = args[1] else {
                    panic!("expected converted f64 argument");
                };
                Ok(Value::Float64((int_of(&args[0]) as f64 - q).abs()))
            }),
        )
        .strict(strict)
        .volatility(volatility)
    };
    let mut b = band_env("band_ops", "", 1).to_builder();
    for (symbol, name, strict, volatility) in [
        ("<->", "distance", true, Volatility::Immutable),
        ("~#", "non_strict", false, Volatility::Immutable),
        ("~%", "unstable", true, Volatility::Stable),
    ] {
        b = b
            .register_function(function(name, strict, volatility))
            .unwrap()
            .register_operator(HostOperator::new(symbol, name, "band", "f64"))
            .unwrap();
    }
    let b = b
        .component("other", |b| {
            b.register_function(function("other_distance", true, Volatility::Immutable))?
                .register_operator(HostOperator::new("~?", "other_distance", "band", "f64"))
        })
        .unwrap();
    let calls = Arc::new(Mutex::new(0));
    let count = calls.clone();
    let order = jed::HostGistOrder {
        symbol: "<->".into(),
        right: "f64".into(),
        prepare: Arc::new(move |probe| {
            assert!(matches!(probe, Value::Float64(13.0)));
            *count.lock().unwrap() += 1;
            Some(Box::new(|_| f64::NAN)) // Unknown bound, still recheck each row.
        }),
    };
    let register = |ordering| {
        let op = HostGistOpclass {
            name: "nearest_ops".into(),
            ordering,
            union: Some(Arc::new(|_, _| vec![0])),
            ..Default::default()
        };
        b.clone().register_named_gist_opclass("band", op)
    };
    let code = |result: jed::Result<jed::EnvironmentBuilder>| result.err().unwrap().code();
    for (symbol, right, want) in [
        ("<!!>", "f64", "42883"),
        ("~?", "f64", "42501"),
        ("~#", "f64", "22023"),
        ("~%", "f64", "22023"),
        ("~=", "i64", "22023"),
    ] {
        let mut o = order.clone();
        o.symbol = symbol.into();
        o.right = right.into();
        assert_eq!(code(register(vec![o])), want);
    }
    assert_eq!(code(register(vec![order.clone(), order.clone()])), "22023");
    let mut db = Database::create_memory(jed::MemoryOptions {
        environment: register(vec![order]).unwrap().build().to_builder().build(),
        ..Default::default()
    })
    .unwrap();
    want_host_ok(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, v band)");
    want_host_ok(
        &mut db,
        "INSERT INTO t VALUES (1, '9'), (2, '13'), (3, '11')",
    );
    want_host_ok(&mut db, "CREATE INDEX ix ON t USING gist(v nearest_ops)");
    let query = "SELECT id FROM t ORDER BY v <-> 13::f32 LIMIT 2";
    assert!(band_plan(&mut db, query).contains("GiST nearest: using ix"));
    assert_eq!(ints(&mut db, query), [2, 3]);
    assert_eq!(*calls.lock().unwrap(), 1);
}

#[test]
fn named_class_registration() {
    let code = |result: jed::Result<jed::EnvironmentBuilder>| result.err().unwrap().code();
    let b = Environment::builder()
        .register_type(HostType::new_bool(
            "band",
            BAND_COMPONENT,
            |s| Ok(s == "yes"),
            |v| v.to_string(),
        ))
        .unwrap();
    let register = |b: jed::EnvironmentBuilder| {
        b.register_named_gist_opclass("band", equality_class("eq_ops", 1))
    };
    assert_eq!(code(register(b.clone())), "42704");
    let b = b
        .register_gist_opclass("band", equality_class("default_ops", 1))
        .unwrap();
    assert_eq!(
        code(
            b.clone()
                .register_named_gist_opclass("band", equality_class("default_ops", 1))
        ),
        "42710"
    );
    assert_eq!(code(b.clone().component("other", register)), "42501");
    let b = register(b).unwrap().build().to_builder();
    assert_eq!(code(register(b)), "42710");
}

#[test]
fn named_class_reopen_and_reindex() {
    let path = tmp("opclass_named.jed");
    let base = band_env("band_ops", "", 1);
    let env = |version| {
        base.to_builder()
            .register_named_gist_opclass("band", equality_class("eq_ops", version))
            .unwrap()
            .build()
    };
    create_file(
        &path,
        env(1),
        &[
            "CREATE TABLE b (id i64 PRIMARY KEY, v band)",
            "CREATE INDEX b_v ON b USING gist (v eq_ops)",
            "INSERT INTO b SELECT i, i::text::band FROM generate_series(1,300) AS s(i)",
            "CREATE TABLE t (id i64 PRIMARY KEY, v band, n i32)",
            "CREATE INDEX mix ON t USING gist (v, n, v eq_ops)",
            "CREATE TABLE e (id i64 PRIMARY KEY, v band, n i32, CONSTRAINT ex EXCLUDE USING gist (v eq_ops WITH =, n WITH =))",
        ],
    );
    let sql = "SELECT id FROM b WHERE v = '12'::band";
    let mut db = open_file(&path, base.clone());
    assert!(!band_plan(&mut db, sql).contains("GiST"));
    assert_eq!(ints(&mut db, sql), [12]);
    want_host_code(&mut db, "DELETE FROM b WHERE id = 12", "XX002");
    want_host_code(&mut db, "REINDEX INDEX mix", "42704");
    want_host_code(&mut db, "ALTER TABLE t ALTER COLUMN n TYPE i64", "42704");
    drop(db);

    let mut db = open_file(&path, env(2));
    assert!(!band_plan(&mut db, sql).contains("GiST"));
    want_host_code(&mut db, "INSERT INTO b VALUES (301, '1')", "XX002");
    assert!(full_check(&db).skipped.iter().any(|s| s.object == "b_v"));
    want_host_ok(&mut db, "REINDEX INDEX b_v");
    want_host_ok(&mut db, "REINDEX INDEX mix");
    want_host_ok(&mut db, "REINDEX INDEX ex");
    drop(db);

    let mut db = open_file(&path, env(2));
    assert!(band_plan(&mut db, sql).contains("GiST bound: using b_v"));
    assert_eq!(ints(&mut db, sql), [12]);
    want_host_ok(&mut db, "INSERT INTO t VALUES (1, '2', 3)");
    let report = full_check(&db);
    assert!(report.ok() && report.skipped.is_empty());
    drop(db);

    let mut removed_operator = equality_class("eq_ops", 3);
    removed_operator.operators.clear();
    let mut db = open_file(
        &path,
        base.to_builder()
            .register_named_gist_opclass("band", removed_operator)
            .unwrap()
            .build(),
    );
    want_host_code(&mut db, "REINDEX INDEX ex", "42809");
    want_host_code(&mut db, "ALTER TABLE e ALTER COLUMN n TYPE i64", "42809");
    drop(db);
    remove_db(&path);
}

#[test]
fn gist_expression_reopen() {
    // No column names the result type. A file can open and retain its original
    // bounds even without the extension, or with a new projection or class.
    let path = tmp("gist_expression.jed");
    let env = |function_version: u32, class_version, type_version| {
        versioned_band_env("band_ops", "", 1, type_version)
            .to_builder()
            .register_named_gist_opclass("band", equality_class("eq_ops", class_version))
            .unwrap()
            .register_function(
                HostFunction::new(
                    "project_band",
                    vec!["i64"],
                    "band",
                    Box::new(move |_, args: &[Value]| {
                        Ok(Value::host_int(
                            "band",
                            int_of(&args[0]) + i64::from(function_version),
                        ))
                    }),
                )
                .volatility(Volatility::Immutable)
                .component_id(BAND_COMPONENT)
                .semantic_version(function_version),
            )
            .unwrap()
            .build()
    };
    create_file(
        &path,
        env(1, 1, 1),
        &[
            "CREATE TABLE b (id i64 PRIMARY KEY)",
            "INSERT INTO b SELECT i FROM generate_series(1,300) s(i)",
            "CREATE INDEX projected ON b USING gist (project_band(id) eq_ops)",
        ],
    );
    let sql = "SELECT id FROM b WHERE project_band(id) = '12'::band";
    let mut db = open_file(&path, Environment::builder().build());
    assert_eq!(ints(&mut db, "SELECT id FROM b WHERE id=11"), [11]);
    want_host_code(&mut db, "REINDEX INDEX projected", "42883");
    assert!(
        full_check(&db)
            .skipped
            .iter()
            .any(|s| s.object == "projected")
    );
    drop(db);

    let mut db = open_file(&path, env(1, 1, 2));
    want_host_code(&mut db, "REINDEX INDEX projected", "XX002");
    want_host_code(&mut db, "INSERT INTO b VALUES (301)", "XX002");
    drop(db);

    let mut db = open_file(&path, env(1, 1, 1));
    assert!(band_plan(&mut db, sql).contains("using projected"));
    assert_eq!(ints(&mut db, sql), [11]);
    drop(db);

    for config in [env(1, 2, 1), env(2, 1, 1)] {
        let mut db = open_file(&path, config);
        assert!(!band_plan(&mut db, sql).contains("using projected"));
        want_host_code(&mut db, "INSERT INTO b VALUES (301)", "XX002");
        assert!(
            full_check(&db)
                .skipped
                .iter()
                .any(|s| s.object == "projected")
        );
    }
    let mut db = open_file(&path, env(2, 2, 1));
    want_host_ok(&mut db, "REINDEX INDEX projected");
    drop(db);
    let mut db = open_file(&path, env(2, 2, 1));
    assert!(band_plan(&mut db, sql).contains("using projected"));
    assert_eq!(ints(&mut db, sql), [10]);
    want_host_ok(&mut db, "INSERT INTO b VALUES (301)");
    let report = full_check(&db);
    assert!(report.ok() && report.skipped.is_empty());
    drop(db);
    remove_db(&path);
}

// A zero version omits the registration. Only the variable-width type can
// opt out of comparison, so its expression keys require host GiST bounds.
fn label_env(fixed: bool, typ: u32, function: u32, class: u32, tz: bool) -> Environment {
    let mut b = Environment::builder();
    if tz {
        b = b
            .load_time_zone_data(include_bytes!("../../../spec/tz/fixtures/tzdata.jtz"))
            .unwrap();
    }
    if typ == 0 {
        return b.build();
    }
    let input = |s: &str| Ok(s.as_bytes().to_vec());
    let output = |v: &[u8]| String::from_utf8_lossy(v).into_owned();
    let label = if fixed {
        HostType::new_bytes("label", "test/label", 1, input, output)
    } else {
        HostType::new("label", "test/label", input, output).not_comparable()
    };
    b = b.register_type(label.with_version(typ)).unwrap();
    if function != 0 {
        b = b
            .register_function(
                HostFunction::new(
                    "as_label",
                    vec!["text"],
                    "label",
                    Box::new(|_, args| Ok(Value::host("label", args[0].render().into_bytes()))),
                )
                .component_id("test/as_label")
                .volatility(Volatility::Immutable)
                .semantic_version(function),
            )
            .unwrap();
    }
    if class != 0 {
        b = b
            .register_gist_opclass(
                "label",
                HostGistOpclass {
                    name: "label_ops".into(),
                    version: class,
                    union: Some(Arc::new(|_, _| vec![])),
                    consistent: Some(Arc::new(|_, _, _| true)),
                    ..Default::default()
                },
            )
            .unwrap();
    }
    b.build()
}

#[test]
fn gist_expression_dependencies() {
    let path = tmp("dependencies.jed");
    let original = label_env(false, 1, 1, 1, true);
    create_file(
        &path,
        original.clone(),
        &[
            "CREATE TABLE t(id i32 PRIMARY KEY, raw text, stamp timestamptz)",
            "INSERT INTO t SELECT i,i::text,NULL FROM generate_series(1,30) i",
            "CREATE INDEX projected ON t USING gist(id,as_label(raw),as_label(raw) label_ops) WHERE raw IS NOT NULL AND (stamp AT TIME ZONE 'America/New_York') IS NULL",
        ],
    );
    let check = |db: &Database, expected: &[(&str, &str)]| {
        let report = full_check(db);
        assert!(report.ok(), "{report:?}");
        let skips: Vec<_> = report
            .skipped
            .iter()
            .map(|s| (s.object.as_str(), s.reason))
            .collect();
        assert_eq!(skips, expected);
    };
    check(&open_file(&path, original), &[]);
    let insert = "INSERT INTO t VALUES (31,'31',NULL)";
    let cases = include_str!("../../../spec/conformance/storage/gist_dependencies.tsv");
    for line in cases.lines() {
        if line.is_empty() || line.starts_with('#') {
            continue;
        }
        let fields: Vec<_> = line.split('\t').collect();
        let [typ, function, class, tz, reason, code] = fields.as_slice() else {
            panic!("malformed scenario {line}");
        };
        let env = label_env(
            false,
            typ.parse().unwrap(),
            function.parse().unwrap(),
            class.parse().unwrap(),
            *tz == "1",
        );
        let mut db = open_file(&path, env);
        assert_eq!(ints(&mut db, "SELECT count(*) FROM t"), [30], "{line}");
        check(&db, &[("projected", reason)]);
        want_host_code(&mut db, insert, code);
    }
    let current = label_env(false, 1, 2, 2, true);
    let mut db = open_file(&path, current.clone());
    want_host_ok(&mut db, "REINDEX INDEX projected");
    want_host_ok(&mut db, "UPDATE t SET raw=NULL WHERE id=2");
    want_host_ok(&mut db, "DELETE FROM t WHERE id=3");
    want_host_ok(&mut db, insert);
    check(&db, &[]);
    drop(db);
    let mut db = open_file(&path, current);
    check(&db, &[]);
    want_host_ok(&mut db, "DROP INDEX projected");
    drop(db);
    let mut db = open_file(&path, Environment::builder().build());
    want_host_ok(&mut db, "INSERT INTO t VALUES (32,'32',NULL)");
    check(&db, &[]);
    drop(db);
    remove_db(&path);
}

#[test]
fn gist_class_is_part_of_type_identity() {
    for fixed in [false, true] {
        let path = tmp("labels.jed");
        let original = label_env(fixed, 1, 1, 0, false);
        create_file(
            &path,
            original.clone(),
            &[
                "CREATE TABLE t(raw text, k label GENERATED ALWAYS AS (as_label(raw)) STORED)",
                "INSERT INTO t(raw) VALUES ('a')",
            ],
        );
        let mut db = open_file(&path, label_env(fixed, 1, 1, 1, false));
        want_host_code(&mut db, "SELECT k FROM t", "XX002");
        want_host_code(&mut db, "CREATE INDEX labels ON t USING gist(k)", "XX002");
        drop(db);
        let mut db = open_file(&path, original);
        want_host_ok(&mut db, "SELECT k FROM t");
        drop(db);
        remove_db(&path);
    }
}

#[test]
fn host_opclass_deps_reopen_matching() {
    let path = tmp("opclass_match.jed");
    create_band_file(&path);
    // The type's own identity, spelled out, is the same recorded opclass.
    let mut db = open_file(&path, band_env("band_ops", BAND_COMPONENT, 0));
    let plan = band_plan(&mut db, BAND_QUERY);
    assert!(
        plan.contains("GiST bound: using b_v"),
        "plan {plan:?} does not read b_v"
    );
    want_host_ok(&mut db, "INSERT INTO b VALUES (4, '15')");
    assert_eq!(ints(&mut db, BAND_QUERY), [1, 3, 4]);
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
fn host_opclass_deps_reopen_stale() {
    let cases: [(&str, fn() -> Environment); 3] = [
        ("version", || band_env("band_ops", "", 2)),
        ("component", || band_env("band_ops", "org.other/band", 0)),
        ("name", || band_env("band_ops2", "", 0)),
    ];
    for (name, env) in cases {
        let path = tmp(&format!("opclass_stale_{name}.jed"));
        create_band_file(&path);
        let mut db = open_file(&path, env());
        // Reads skip the stale index and answer the same rows.
        let plan = band_plan(&mut db, BAND_QUERY);
        assert!(
            !plan.contains("GiST"),
            "{name}: plan {plan:?} reads the stale index"
        );
        assert_eq!(ints(&mut db, BAND_QUERY), [1, 3], "{name}");
        // Every write that maintains it is refused.
        want_host_code(&mut db, "INSERT INTO b VALUES (4, '15')", "XX002");
        want_host_code(&mut db, "UPDATE b SET v = '16' WHERE id = 1", "XX002");
        want_host_code(&mut db, "DELETE FROM b WHERE id = 1", "XX002");
        let report = full_check(&db);
        assert!(
            report
                .skipped
                .iter()
                .any(|s| s.object == "b_v" && s.reason == kinds::SKIP_MISSING_HOST_TYPE),
            "{name}: integrity skipped {:#?}, want b_v missing_host_type",
            report.skipped
        );
        drop(db);
        remove_db(&path);
    }
}

/// REINDEX rebuilds the index under the current opclass and records it, after which the old
/// registration is the stale one.
#[test]
fn host_opclass_deps_rebuild() {
    let path = tmp("opclass_rebuild.jed");
    create_band_file(&path);
    let mut db = open_file(&path, band_env("band_ops", "", 2));
    want_host_ok(&mut db, "REINDEX INDEX b_v");
    want_host_ok(&mut db, "INSERT INTO b VALUES (4, '15')");
    let plan = band_plan(&mut db, BAND_QUERY);
    assert!(
        plan.contains("GiST bound: using b_v"),
        "plan {plan:?} does not read the rebuilt b_v"
    );
    drop(db);
    let mut db = open_file(&path, band_env("band_ops", "", 2));
    want_host_ok(&mut db, "INSERT INTO b VALUES (5, '11')");
    assert_eq!(ints(&mut db, BAND_QUERY), [1, 3, 4, 5]);
    drop(db);
    let mut db = open_file(&path, band_env("band_ops", "", 0));
    want_host_code(&mut db, "INSERT INTO b VALUES (6, '1')", "XX002");
    drop(db);
    remove_db(&path);
}

/// A bool-class type may register an opclass too: its routines see the one key byte.
#[test]
fn host_opclass_bool_class() {
    let seen: Arc<Mutex<Vec<Vec<u8>>>> = Arc::new(Mutex::new(Vec::new()));
    let leaf_seen = seen.clone();
    let env = Environment::builder()
        .register_type(HostType::new_bool(
            "yes",
            "com.example/yes",
            |s: &str| {
                s.parse::<bool>().map_err(|_| {
                    jed::EngineError::new(jed::SqlState::InvalidTextRepresentation, "bad yes")
                })
            },
            |v: bool| v.to_string(),
        ))
        .unwrap()
        .register_function(
            HostFunction::new(
                "yes_is",
                vec!["yes", "boolean"],
                "boolean",
                Box::new(|_ctx, args: &[Value]| {
                    let host = args[0].as_host_bool().expect("a yes value");
                    let Value::Bool(b) = args[1] else {
                        unreachable!("a boolean argument")
                    };
                    Ok(Value::Bool(host == b))
                }),
            )
            .volatility(Volatility::Immutable)
            .component_id("com.example/yes"),
        )
        .unwrap()
        .register_operator(HostOperator::new("~=", "yes_is", "yes", "boolean"))
        .unwrap()
        .register_gist_opclass(
            "yes",
            HostGistOpclass {
                predicate_bounds: Vec::new(),
                ordering: Vec::new(),
                name: "yes_ops".to_string(),
                operators: vec![HostGistOperator {
                    symbol: "~=".to_string(),
                    right: "boolean".to_string(),
                }],
                // A bound is a bitset of the values under it: bit k for the key byte k (0 false,
                // 1 true).
                leaf_key: Some(Arc::new(move |k: &[u8]| {
                    leaf_seen.lock().unwrap().push(k.to_vec());
                    vec![1 << (k[0] & 1)]
                })),
                union: Some(Arc::new(|a: &[u8], c: &[u8]| vec![a[0] | c[0]])),
                canonical_union: false,
                consistent: Some(Arc::new(|bound: &[u8], _: &str, q: &Value| {
                    let bit = if matches!(q, Value::Bool(true)) { 2 } else { 1 };
                    bound[0] & bit != 0
                })),
                component_id: String::new(),
                version: 0,
            },
        )
        .unwrap()
        .build();
    let path = tmp("opclass_bool.jed");
    create_file(
        &path,
        env.clone(),
        &[
            "CREATE TABLE y (id i64 PRIMARY KEY, v yes)",
            "INSERT INTO y VALUES (1, 'true'), (2, 'false'), (3, 'true')",
            "CREATE INDEX y_v ON y USING gist (v)",
        ],
    );
    let mut db = open_file(&path, env);
    assert_eq!(
        ints(&mut db, "SELECT id FROM y WHERE v ~= true ORDER BY id"),
        [1, 3]
    );
    let seen = seen.lock().unwrap();
    assert!(!seen.is_empty(), "leaf_key never called");
    for k in seen.iter() {
        assert!(
            k.len() == 1 && k[0] <= 1,
            "leaf_key saw {k:x?}, want one key byte 0 or 1"
        );
    }
    drop(db);
    remove_db(&path);
}
