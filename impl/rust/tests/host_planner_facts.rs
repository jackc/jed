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
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message))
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
            Box::new(
                |_ctx: &mut jed::HostContext<'_>, a: &[Value]| -> jed::Result<Value> {
                    Ok(a[0].clone())
                },
            ),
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
            .unwrap_or_else(|e| panic!("register: {}", e.message));
    }
    let mut db = Database::create_memory(MemoryOptions {
        environment: b.build(),
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default());
    for s in [
        "CREATE TABLE a (id i32 PRIMARY KEY, x i64)",
        "CREATE TABLE b (id i32 PRIMARY KEY, aid i32)",
        "INSERT INTO a VALUES (1, 1), (2, 2), (3, 3)",
        "INSERT INTO b VALUES (10, 1), (11, 2), (12, 3)",
    ] {
        db.query_outcome(s, &[])
            .unwrap_or_else(|e| panic!("setup {s:?}: {}", e.message));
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
