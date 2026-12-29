// Host-only choices and prepared cache lifetimes (spec/design/plan-replay.md).
use jed::{Database, MemoryOptions, Session, SessionOptions, Value};

fn fixture() -> (Database, Session) {
    let db = Database::create_memory(MemoryOptions::default()).unwrap();
    let mut session = db
        .session(SessionOptions {
            capture_plan: true,
            max_cost: crate::Limit::At(100_000),
            lifetime_max_cost: crate::Limit::At(1_000_000),
            ..Default::default()
        })
        .unwrap();
    session
        .execute_script(
            "CREATE TABLE t (id i64 PRIMARY KEY, v i64);
         INSERT INTO t SELECT g, g FROM generate_series(1, 20) AS g;
         CREATE INDEX \"x y\" ON t (v);",
        )
        .unwrap();
    (db, session)
}

#[test]
fn replay_profiles_and_edit_legal_accesses() {
    let (db, mut s) = fixture();
    let sql = "SELECT a.id FROM t a JOIN t b ON a.id=b.v ORDER BY a.id";
    let mut natural = s.query(sql, &[]).unwrap();
    let stmt = s
        .prepare_with_plan(sql, natural.stats().plan_choices)
        .unwrap();
    let answer = natural.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
    for _ in 0..2 {
        let mut replay = s.query(&stmt, &[]).unwrap();
        assert_eq!(
            answer,
            replay.by_ref().collect::<jed::Result<Vec<_>>>().unwrap()
        );
        assert_eq!(natural.stats(), replay.stats());
    }
    let mut plain = db
        .session(SessionOptions {
            max_cost: crate::Limit::At(100_000),
            lifetime_max_cost: crate::Limit::At(1_000_000),
            ..Default::default()
        })
        .unwrap();
    for request in [
        ["v1", "1 scan full", "2 nested full"],
        ["v1", "2 scan full", "1 hash full"],
        ["v1", "1 scan full", "2 inl btree:x y"],
    ] {
        let stmt = plain.prepare_with_plan(sql, &request).unwrap();
        let mut rows = plain.query(&stmt, &[]).unwrap();
        assert!(rows.stats().plan_choices.is_empty());
        assert_eq!(
            answer,
            rows.by_ref().collect::<jed::Result<Vec<_>>>().unwrap()
        );
        let mut profiled = s.query(&stmt, &[]).unwrap();
        assert_eq!(profiled.stats().plan_choices, request);
        assert_eq!(
            answer,
            profiled.by_ref().collect::<jed::Result<Vec<_>>>().unwrap()
        );
        profiled.close();
        assert_eq!(profiled.stats().plan_choices, request);
        assert_eq!(rows.cost(), profiled.cost());
    }
}

#[test]
fn enforce_on_custom_plans_and_after_ddl() {
    let (_, mut s) = fixture();
    let sql = "SELECT id FROM t WHERE v=$1";
    let forced = s
        .prepare_with_plan(sql, &["v1", "1 scan btree:x y"])
        .unwrap();
    for k in [10, 6, 10] {
        let mut rows = s.query(&forced, &[Value::Int(k)]).unwrap();
        assert_eq!(rows.stats().plan_choices, ["v1", "1 scan btree:x y"]);
        assert_eq!(rows.next().unwrap().unwrap(), [Value::Int(k)]);
        assert!(rows.next().is_none());
    }
    s.execute("DROP INDEX \"x y\"", &[]).unwrap();
    let error = s.query(&forced, &[Value::Int(10)]).err().unwrap();
    assert_eq!(error.code(), "22023");
    assert_eq!(error.message(), "plan request unavailable at step 1");
    let rows = s.query(sql, &[Value::Int(10)]).unwrap();
    assert_eq!(rows.stats().plan_choices, ["v1", "1 scan full"]);
    s.execute("CREATE INDEX \"x y\" ON t(v) WHERE id < 4", &[])
        .unwrap();
    let error = s.query(&forced, &[Value::Int(10)]).err().unwrap();
    assert_eq!(error.code(), "22023");
}

#[test]
fn reverse_scans_and_subquery_scope() {
    let (_, mut s) = fixture();
    for (sql, choice) in [
        (
            "SELECT id FROM t ORDER BY id DESC LIMIT 3",
            "1 reverse full",
        ),
        (
            "SELECT id FROM t ORDER BY v DESC LIMIT 3",
            "1 reverse btree:x y",
        ),
        (
            "SELECT id FROM t WHERE id=(SELECT max(v) FROM t)",
            "1 scan full",
        ),
    ] {
        let stmt = s.prepare_with_plan(sql, &["v1", choice]).unwrap();
        let mut rows = s.query(&stmt, &[]).unwrap();
        assert_eq!(rows.stats().plan_choices, ["v1", choice]);
        assert_eq!(rows.next().unwrap().unwrap(), [Value::Int(20)]);
    }
}

#[test]
fn greedy_driver_and_dp_disconnected_step() {
    let (_, mut s) = fixture();
    let sql = "SELECT count(*) FROM t a JOIN t b ON a.id=b.id JOIN t c ON b.id=c.id";
    let stmt = s
        .prepare_with_plan(sql, &["v1", "1 * *", "3 nested full", "2 inl pk"])
        .unwrap();
    let mut rows = s.query(&stmt, &[]).unwrap();
    assert_eq!(
        rows.stats().plan_choices,
        ["v1", "1 scan full", "3 nested full", "2 inl@1 pk"]
    );
    assert_eq!(rows.next().unwrap().unwrap(), [Value::Int(20)]);
    assert!(rows.next().is_none());
    for step in ["3 inl@1 pk", "2 inl@2 pk", "3 hash full"] {
        let unavailable = s.prepare_with_plan(sql, &["v1", "1 * *", step]).unwrap();
        let error = s.query(&unavailable, &[]).err().unwrap();
        assert_eq!(error.message(), "plan request unavailable at step 2");
    }
    let by_where = "SELECT count(*) FROM t a JOIN t b ON a.id=b.id CROSS JOIN t c WHERE a.id=c.id";
    let request = ["v1", "1 scan full", "3 inl@where pk", "2 inl@1 pk"];
    let probe = s.prepare_with_plan(by_where, &request).unwrap();
    let mut rows = s.query(&probe, &[]).unwrap();
    assert_eq!(rows.stats().plan_choices, request);
    assert_eq!(rows.next().unwrap().unwrap(), [Value::Int(20)]);

    let mut large = "SELECT count(*) FROM t a1".to_string();
    for i in 2..=9 {
        large.push_str(&format!(" JOIN t a{i} ON a1.id=a{i}.id"));
    }
    let prefix = s.prepare_with_plan(&large, &["v1", "9 * *"]).unwrap();
    let mut rows = s.query(&prefix, &[]).unwrap();
    let replay = s
        .prepare_with_plan(&large, rows.stats().plan_choices)
        .unwrap();
    assert_eq!(rows.stats().plan_choices[1], "9 scan full");
    assert_eq!(rows.next().unwrap().unwrap(), [Value::Int(20)]);
    assert!(rows.next().is_none());
    let mut again = s.query(&replay, &[]).unwrap();
    assert_eq!(again.next().unwrap().unwrap(), [Value::Int(20)]);
    assert!(again.next().is_none());
    assert_eq!(rows.stats(), again.stats());
}

#[test]
fn reject_unsupported_and_malformed_before_execution() {
    let (_, mut s) = fixture();
    let sql = "SELECT id FROM t";
    for request in [
        &["v1"][..],
        &["v2", "1 * *"],
        &["v1", "01 * *"],
        &["v1", "1 * *", "1 * *"],
        &["v1", "1 inl@64 pk"],
        &["v1", "1 * btree:"],
        &["v1", "1 scan full "],
        &["v1", "1 scan btree:\0"],
        &["v1", &format!("1 scan btree:{}", "é".repeat(8192))],
    ] {
        let error = s.prepare_with_plan(sql, request).err().unwrap();
        assert_eq!(error.code(), "22023");
        assert_eq!(error.message(), "invalid plan request");
    }
    for text in [
        "DELETE FROM t",
        "VALUES (1)",
        "SELECT nextval('seq')",
        "EXPLAIN SELECT id FROM t",
    ] {
        assert_eq!(
            s.prepare_with_plan(text, &["v1", "1 * *"])
                .err()
                .unwrap()
                .code(),
            "0A000"
        );
    }
    for text in [
        "SELECT 1",
        "SELECT * FROM t a LEFT JOIN t b ON a.id=b.id",
        "SELECT * FROM (SELECT id FROM t) q",
        "SELECT MAX(v) FROM t",
    ] {
        assert!(
            s.query(text, &[]).unwrap().stats().plan_choices.is_empty(),
            "{text}"
        );
        let stmt = s.prepare_with_plan(text, &["v1", "1 * *"]).unwrap();
        assert_eq!(s.query(&stmt, &[]).err().unwrap().code(), "0A000", "{text}");
    }
    let stmt = s.prepare_with_plan(sql, &["v1", "1 scan full"]).unwrap();
    s.execute_script(
        "DROP TABLE t; CREATE SEQUENCE seq; CREATE VIEW t AS SELECT nextval('seq') AS id;",
    )
    .unwrap();
    assert_eq!(s.query(&stmt, &[]).err().unwrap().code(), "0A000");
    assert_eq!(
        s.query("SELECT nextval('seq')", &[])
            .unwrap()
            .next()
            .unwrap()
            .unwrap(),
        [Value::Int(1)]
    );
}

#[test]
fn enforce_both_budgets_without_capture() {
    let (db, s) = fixture();
    let stmt = s
        .prepare_with_plan(
            "SELECT count(*) FROM t a JOIN t b ON a.id=b.id",
            &["v1", "1 scan full", "2 nested full"],
        )
        .unwrap();
    for (max_cost, lifetime_max_cost, code) in [(100, 10000, "54P01"), (10000, 100, "54P02")] {
        let mut plain = db
            .session(SessionOptions {
                max_cost: crate::Limit::effective((max_cost) as u64),
                lifetime_max_cost: crate::Limit::effective(lifetime_max_cost as u64),
                ..Default::default()
            })
            .unwrap();
        assert_eq!(plain.execute(&stmt, &[]).unwrap_err().code(), code);
    }
}
