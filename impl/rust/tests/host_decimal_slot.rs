//! The fixed-width slot of a decimal-class host column naming decimal_io (format v89,
//! spec/design/builtin-registration.md §7 step 7f; host-types.md §8): the parts the corpus cannot
//! reach (CLAUDE.md §7) — the stored class a typmod selects, against numeric(p,s)'s, and the reopen
//! verdicts (with, without and under a changed registration, and a REINDEX of an index over the
//! slot). The flag's XX001s are the type directory's unit test `type_dir_dec_pack_flag`, the slot's
//! bytes `host_decimal_slot_is_numerics` in format.rs; the SQL behavior is
//! types/host_class_lanes_jed.test, the bytes the host_class_lanes_table.jed golden. Mirrors Go's
//! host_decimal_slot_test.go.

use std::collections::HashMap;

use jed::catalog::{ColType, EnumMap, store_col_type};
use jed::value::Value;
use jed::{
    Database, Decimal, Environment, HostType, IntegrityCheckOptions, IntegrityLevel, MemoryOptions,
    Outcome,
};

use super::host_functions::{create_file, open_file, remove_db, want_host_code, want_host_ok};

/// A process-unique path for a test database (parallel suites in other worktrees share the temp
/// directory).
fn tmp(name: &str) -> std::path::PathBuf {
    std::path::PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("{}_{name}", std::process::id()))
}

fn dec_in(s: &str) -> jed::Result<Decimal> {
    crate::executor::parse_decimal_literal(s)
}

fn dec_out(d: &Decimal) -> String {
    d.render()
}

/// A decimal-class type's own typmod_apply: decimal_io's packing, applied as numeric's.
fn own_dec_apply(d: Decimal, tm: i32, explicit: bool) -> jed::Result<Decimal> {
    match crate::engine_codec::decimal_host_typmod_apply(Value::Decimal(d), tm, explicit)? {
        Value::Decimal(d) => Ok(d),
        other => panic!("{other:?}"),
    }
}

/// A decimal-class type with a typmod of its own (numeric's rules, registered by the host).
fn own_typmod(name: &str) -> HostType {
    HostType::new_decimal(name, "test/dec", dec_in, dec_out).with_decimal_typmod(
        crate::engine_codec::decimal_host_typmod_in,
        crate::engine_codec::decimal_host_typmod_out,
        own_dec_apply,
    )
}

/// money2 (decimal_io, or under `money2_own` a decimal-class type with its own typmod) and money3, a
/// decimal-class type with its own typmod.
fn dec_slot_env(money2_version: u32, money2_own: bool) -> Environment {
    let m2 = if money2_own {
        own_typmod("money2")
    } else {
        HostType::new_codec("money2", "test/dec", "decimal_io")
    }
    .with_version(money2_version);
    Environment::builder()
        .register_type(m2)
        .unwrap()
        .register_type(own_typmod("money3"))
        .unwrap()
        .build()
}

fn joined(db: &mut Database, sql: &str) -> String {
    match db
        .query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()))
    {
        Outcome::Query { rows, .. } => rows
            .iter()
            .map(|r| r.iter().map(Value::render).collect::<Vec<_>>().join("|"))
            .collect::<Vec<_>>()
            .join("; "),
        Outcome::Statement { .. } => String::new(),
    }
}

/// A money2(p,s) table column stores exactly as numeric(p,s) does; a field, an element, a type with
/// a typmod of its own and an unmodified use keep the variable-width codec.
#[test]
fn host_decimal_slot_column_class() {
    let mut db = Database::create_memory(MemoryOptions {
        environment: dec_slot_env(1, false),
        ..Default::default()
    })
    .unwrap();
    for sql in [
        "CREATE DOMAIN dm AS money2(8,2)",
        "CREATE DOMAIN dn AS numeric(8,2)",
        "CREATE TYPE cm AS (a money2(8,2))",
        "CREATE TABLE t (id i32 PRIMARY KEY, \
         a money2(4,2), an numeric(4,2), b money2(9,3), bn numeric(9,3), c money2(18,0), cn numeric(18,0), \
         d money2(38,-5), dn numeric(38,-5), e money2(3,-2), en numeric(3,-2), f money2(39,2), fn numeric(39,2), \
         g money2, gn numeric, h dm, hn dn, i money2(8,2)[], j cm, k money3(8,2))",
    ] {
        want_host_ok(&mut db, sql);
    }
    let t = db.table("t").expect("table t");
    let types: HashMap<_, _> = [("cm".to_string(), db.composite_type("cm").unwrap())]
        .into_iter()
        .collect();
    let col = |name: &str| {
        let c = &t.columns[t.column_index(name).unwrap()];
        store_col_type(c, &types, &EnumMap::new())
    };
    let slot = |ct: &ColType| match ct {
        ColType::Host(u) => u.slot.map_or((0, 0), |s| (s.width, s.scale)),
        ColType::FixedDecimal { width, scale } => (*width, *scale),
        _ => (0, 0),
    };
    let dec = |neg: bool, digits: &str, scale: u32| {
        Value::Decimal(Decimal::from_digits_scale(neg, digits, scale))
    };
    for (h, n, v) in [
        ("a", "an", dec(true, "1234", 2)),
        ("b", "bn", dec(false, "123456789", 3)),
        ("c", "cn", dec(true, "999999999999999999", 0)),
        ("d", "dn", dec(false, "12300000", 0)),
        ("e", "en", dec(false, "99800", 0)),
        ("f", "fn", dec(false, "125", 2)),
        ("g", "gn", dec(true, "125", 3)),
        ("h", "hn", dec(false, "125", 2)),
    ] {
        let (ht, nt) = (col(h), col(n));
        assert_eq!(slot(&ht), slot(&nt), "{h}: slot");
        assert_eq!(
            jed::format::fixed_value_width(&ht),
            jed::format::fixed_value_width(&nt),
            "{h}: leaf class"
        );
        assert_eq!(
            jed::format::is_spillable(&ht),
            jed::format::is_spillable(&nt),
            "{h}: spillable"
        );
        let ColType::Host(u) = &ht else {
            panic!("{h}: the stored type lost its host type: {ht:?}")
        };
        // The slot's bytes are numeric(p,s)'s for the same decimal.
        let hv = crate::host_class_lanes::host_class_value_of(&u.entry, v.clone());
        assert_eq!(
            jed::format::encode_value(&ht, &hv),
            jed::format::encode_value(&nt, &v),
            "{h}: bytes"
        );
    }
    // A column of a domain over money2(8,2) takes the slot, as one over numeric(8,2) does.
    let widths: Vec<u8> = ["a", "b", "c", "d", "f", "h"]
        .iter()
        .map(|c| slot(&col(c)).0)
        .collect();
    assert_eq!(widths, [2, 4, 8, 16, 0, 4]);
    match col("i") {
        ColType::Array(e) => assert_eq!(slot(&e), (0, 0), "an element took a slot"),
        other => panic!("i: {other:?}"),
    }
    match col("j") {
        ColType::Composite { fields, .. } => {
            assert_eq!(slot(&fields[0].ty), (0, 0), "a field took a slot")
        }
        other => panic!("j: {other:?}"),
    }
    assert_eq!(
        slot(&col("k")),
        (0, 0),
        "a type with its own typmod took a slot"
    );
}

fn full_check(db: &Database) -> jed::IntegrityReport {
    db.integrity_check(
        "main",
        &IntegrityCheckOptions {
            level: IntegrityLevel::Full,
            max_findings: crate::Limit::Unlimited,
            constraints: true,
            cancel: None,
        },
    )
    .unwrap_or_else(|e| panic!("integrity: {}", e.message()))
}

/// A file written with money2(p,s) slots decodes them on reopen; without the registration, or
/// under a money2 with its own typmod, the type is unavailable (the latter by layout) and the file
/// still opens and checks clean. An index over the slot rebuilds under the registration.
#[test]
fn host_decimal_slot_reopen() {
    let path = tmp("host_decimal_slot.jed");
    create_file(
        &path,
        dec_slot_env(1, false),
        &[
            "CREATE TABLE t (id i32 PRIMARY KEY, m money2(8,2), w money2(30,4), n i32)",
            "INSERT INTO t VALUES (1, '12.345', '-1.23456', 10), \
             (2, NULL, '99999999999999999999999999.9999', 20), (3, '-999999.99', NULL, 30)",
            "CREATE INDEX t_m ON t (m)",
        ],
    );
    let rows = "SELECT id, m, w FROM t ORDER BY m NULLS FIRST";
    let want = "2|NULL|99999999999999999999999999.9999; 3|-999999.99|NULL; 1|12.35|-1.2346";
    for (env, reason) in [
        (dec_slot_env(1, false), ""),
        (Environment::default(), "it is not registered"),
        (
            dec_slot_env(1, true),
            "the database was written with layout decimal with numeric(p,s) slots, but layout decimal is registered",
        ),
    ] {
        let mut db = open_file(&path, env);
        if reason.is_empty() {
            assert_eq!(joined(&mut db, rows), want);
            assert_eq!(
                joined(&mut db, "SELECT id FROM t WHERE m > money2 '0' ORDER BY id"),
                "1"
            );
        } else {
            match db.query_outcome(rows, &[]) {
                Err(e) => assert!(
                    e.code() == "XX002" && e.message().contains(reason),
                    "{}: want XX002 {reason:?}",
                    e.message()
                ),
                Ok(_) => panic!("{rows}: Ok, want XX002 {reason:?}"),
            }
            want_host_code(&mut db, "INSERT INTO t VALUES (4, '1', '1', 40)", "XX002");
        }
        assert_eq!(joined(&mut db, "SELECT sum(n) FROM t"), "60");
        let report = full_check(&db);
        assert!(
            report.findings.is_empty(),
            "{reason:?}: {:#?}",
            report.findings
        );
        drop(db);
    }
    let mut db = open_file(&path, dec_slot_env(1, false));
    want_host_ok(&mut db, "REINDEX INDEX t_m");
    want_host_ok(&mut db, "INSERT INTO t VALUES (4, '0.005', '0.00005', 40)");
    assert_eq!(
        joined(
            &mut db,
            "SELECT id, m, w FROM t WHERE m < money2 '1' ORDER BY m"
        ),
        "3|-999999.99|NULL; 4|0.01|0.0001"
    );
    assert!(full_check(&db).ok());
    drop(db);
    remove_db(&path);
}
