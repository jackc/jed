//! Declared planner facts on host functions (spec/design/builtin-registration.md §3.3 item 1, D2;
//! planner.md §3.2, §3.5): a volatile function never moves, whatever it declares — host-API
//! surface the corpus cannot express (its test extensions register only immutable functions;
//! types/host_planner_facts_jed.test covers the rest). The registration defaults, setters and the
//! class the planner reads are tested in src/executor/trap_class.rs. Mirrors
//! impl/go/host_planner_facts_test.go.

use jed::value::Value;
use jed::{
    Database, Environment, HostFunction, MemoryOptions, Outcome, ScalarType, Session,
    SessionOptions, Volatility,
};

fn query(db: &mut Session, sql: &str) -> Vec<Vec<Value>> {
    match db
        .query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()))
    {
        Outcome::Query { rows, .. } => rows,
        Outcome::Statement { .. } => panic!("expected a query result for {sql:?}"),
    }
}

/// Whether EXPLAIN (VERBOSE) of `sql` shows a scan of `rel` whose pushed filter contains `call`.
fn scan_filter_has(db: &mut Session, sql: &str, rel: &str, call: &str) -> bool {
    query(db, &format!("EXPLAIN (VERBOSE) {sql}"))
        .iter()
        .any(|r| match (r.get(1), r.get(2)) {
            (Some(Value::Text(node)), Some(Value::Text(detail))) => {
                *node == format!("Scan {rel}")
                    && detail.contains("filter=")
                    && detail.contains(call)
            }
            _ => false,
        })
}

#[test]
fn declared_traps_moves_a_conjunct() {
    let fn_ = |name: &str, v: Volatility| {
        HostFunction::new(
            name,
            vec![ScalarType::Int64],
            ScalarType::Int64,
            |_ctx: &mut jed::HostContext<'_>, a: &[Value]| -> jed::Result<Value> {
                Ok(a[0].clone())
            },
        )
        .volatility(v)
    };
    let mut b = Environment::builder();
    for f in [
        fn_("nt_imm", Volatility::Immutable).traps(false),
        fn_("nt_stable", Volatility::Stable).traps(false),
        fn_("nt_vol", Volatility::Volatile).traps(false),
        fn_("may_trap", Volatility::Immutable),
    ] {
        b = b
            .register_function(f)
            .unwrap_or_else(|e| panic!("register: {}", e.message()));
    }
    let mut db = Database::create_memory(MemoryOptions {
        environment: b.build(),
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    for s in [
        "CREATE TABLE a (id i32 PRIMARY KEY, x i64)",
        "CREATE TABLE b (id i32 PRIMARY KEY, aid i32)",
        "INSERT INTO a VALUES (1, 1), (2, 2), (3, 3)",
        "INSERT INTO b VALUES (10, 1), (11, 2), (12, 3)",
    ] {
        db.query_outcome(s, &[])
            .unwrap_or_else(|e| panic!("setup {s:?}: {}", e.message()));
    }
    for (name, moves) in [
        ("nt_imm", true),
        ("nt_stable", true),
        ("nt_vol", false),
        ("may_trap", false),
    ] {
        let sql = format!("SELECT a.id FROM a JOIN b ON a.id = b.aid WHERE {name}(a.x) > 1");
        assert_eq!(
            scan_filter_has(&mut db, &sql, "a", &format!("{name}(")),
            moves,
            "{name}: moved onto a's scan"
        );
        let rows = query(&mut db, &format!("{sql} ORDER BY a.id"));
        assert_eq!(rows.len(), 2, "{name}: rows");
    }
}

#[test]
fn declined_join_projection_does_not_replay_host_predicates() {
    use std::sync::Arc;
    use std::sync::atomic::{AtomicUsize, Ordering};

    let calls = Arc::new(AtomicUsize::new(0));
    let counter = calls.clone();
    let tracked = HostFunction::new(
        "tracked",
        vec![ScalarType::Int64],
        ScalarType::Int64,
        move |_ctx: &mut jed::HostContext<'_>, a: &[Value]| -> jed::Result<Value> {
            counter.fetch_add(1, Ordering::Relaxed);
            Ok(a[0].clone())
        },
    )
    .volatility(Volatility::Immutable)
    .traps(false);
    let mut db = Database::create_memory(MemoryOptions {
        environment: Environment::builder()
            .register_function(tracked)
            .unwrap()
            .build(),
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    db.set_max_cost(crate::Limit::At(1_000_000)).unwrap();
    db.set_lifetime_max_cost(crate::Limit::At(10_000_000))
        .unwrap();
    for sql in [
        "CREATE TABLE a (id i64 PRIMARY KEY, k i64)",
        "CREATE TABLE b (id i64 PRIMARY KEY, k i64)",
        "INSERT INTO a SELECT x, x%2 FROM generate_series(1,32) AS s(x)",
        "INSERT INTO b VALUES (100, 1), (101, 0)",
        "ANALYZE a",
        "ANALYZE b",
    ] {
        db.query_outcome(sql, &[]).unwrap();
    }
    // The checked projection overflows after completing the probes. The
    // ordered evaluator must be the only caller of the host kernel.
    let sql = "SELECT SUM(v) FROM (
        SELECT a.id + 9223372036854775807 AS v FROM a
        WHERE EXISTS (SELECT 1 FROM b WHERE a.k=b.k AND a.id<>b.id AND tracked(b.id)>0)
    ) AS t";
    let check = |db: &mut Session, method: &str, expected: usize| {
        assert!(
            query(db, &format!("EXPLAIN (VERBOSE) {sql}"))
                .iter()
                .any(|r| matches!(&r[2], Value::Text(t) if t.contains(method))),
            "expected {method}"
        );
        assert_eq!(db.query_outcome(sql, &[]).err().unwrap().code(), "22003");
        assert_eq!(calls.swap(0, Ordering::Relaxed), expected, "{method}");
    };
    check(&mut db, "Hash Semi Join", 2); // once per build row
    for stmt in [
        "DELETE FROM a WHERE id > 1",
        "INSERT INTO b SELECT x + 100, x FROM generate_series(2,256) AS s(x)",
        "CREATE INDEX bk ON b(k)",
        "ANALYZE a",
        "ANALYZE b",
    ] {
        db.query_outcome(stmt, &[]).unwrap();
    }
    check(&mut db, "Index Semi Join", 1); // once for the single index hit
}
