// Parameter-sensitive ("custom") plans (spec/design/estimator.md §6.1). That a bound statement plans,
// estimates, and costs exactly like its literal twin is pinned for every core by the shared corpus
// (suites/params/custom_plans.test). These per-core tests pin the plan cache through the public API:
// a value-blind statement keeps one cached plan, a sensitive one re-plans as its value moves between
// statistics classes, and a memo hit equals fresh planning.

use jed::value::Value;
use jed::{Database, MemoryOptions, Session, SessionOptions};

fn mem() -> Session {
    Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap()
}

fn exec(s: &mut Session, sql: &str) {
    s.query_outcome(sql, &[]).unwrap();
}

fn rows(s: &mut Session, sql: &str, params: &[Value]) -> Vec<Vec<Value>> {
    let mut r = s.query(sql, params).unwrap();
    let mut out = Vec::new();
    for row in &mut r {
        out.push(row.unwrap().into_values());
    }
    out
}

/// Drain a prepared query: (rows, final cost).
fn drain(
    s: &mut Session,
    stmt: &jed::PreparedStatement,
    params: &[Value],
) -> (Vec<Vec<Value>>, i64) {
    let mut r = s.query(stmt, params).unwrap();
    let mut out = Vec::new();
    for row in &mut r {
        out.push(row.unwrap().into_values());
    }
    let cost = r.cost();
    (out, cost)
}

/// Drain an ad-hoc query: (rows, final cost).
fn drain_sql(s: &mut Session, sql: &str, params: &[Value]) -> (Vec<Vec<Value>>, i64) {
    let mut r = s.query(sql, params).unwrap();
    let mut out = Vec::new();
    for row in &mut r {
        out.push(row.unwrap().into_values());
    }
    let cost = r.cost();
    (out, cost)
}

/// 1000 items: `cat` is 1 for nine rows in ten (an MCV) and unique otherwise; `tags` holds the
/// common tag `a` on every row and the rare tag `r<i>` on one. Both are indexed and analyzed.
fn seed(s: &mut Session) {
    exec(
        s,
        "CREATE TABLE items (id i32 PRIMARY KEY, cat i32, tags text[])",
    );
    exec(
        s,
        "INSERT INTO items SELECT CAST(g AS i32), \
         CAST(CASE WHEN g % 10 = 0 THEN g ELSE 1 END AS i32), \
         ARRAY['a', 'r' || CAST(g AS text)] FROM generate_series(1, 1000) AS g",
    );
    exec(s, "CREATE INDEX items_cat ON items (cat)");
    exec(s, "CREATE INDEX items_tags ON items USING gin (tags)");
    exec(s, "ANALYZE items");
}

fn cached(stmt: &jed::PreparedStatement) -> (bool, usize, *const ()) {
    let cache = stmt.cache().scan.borrow();
    let cp = cache.as_ref().expect("expected a cache entry");
    (
        cp.sensitive,
        cp.memo.borrow().len(),
        std::rc::Rc::as_ptr(&cp.plan).cast(),
    )
}

fn can_reuse_resolution(stmt: &jed::PreparedStatement) -> bool {
    let cache = stmt.cache().scan.borrow();
    cache.as_ref().unwrap().plan.resolved_scan().is_some()
}

/// A miss may reuse name and type resolution, never the previous bounds,
/// contradiction proof, order or winner. Compare the entire native profile
/// with a separately planned one-shot query, including after invalidation.
#[test]
fn resolved_scan_matches_fresh_planning() {
    let db = Database::create_memory(MemoryOptions::default()).unwrap();
    seed(&mut db.session(SessionOptions::default()).unwrap());
    let mut s = db
        .session(SessionOptions {
            max_cost: crate::Limit::At(1_000_000),
            lifetime_max_cost: crate::Limit::At(100_000_000),
            capture_plan: true,
            capture_paths: true,
            ..Default::default()
        })
        .unwrap();
    let check = |s: &mut Session, sql: &str, stmt: &jed::PreparedStatement, params: &[Value]| {
        let mut actual = s.query(stmt, params).unwrap();
        let mut fresh = s.query(sql, params).unwrap();
        let rows = actual.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
        assert_eq!(
            rows,
            fresh.by_ref().collect::<jed::Result<Vec<_>>>().unwrap()
        );
        assert!(actual.stats().complete && !actual.stats().plan.is_empty());
        assert_eq!(actual.stats(), fresh.stats());
        actual.stats().plan_choices.to_vec()
    };
    use Value::{Int, Null};
    let sql = "SELECT id, tags FROM items WHERE cat = $1 AND id >= $2";
    let stmt = s.prepare(sql).unwrap();
    let common = check(&mut s, sql, &stmt, &[Int(1), Int(1)]);
    assert!(can_reuse_resolution(&stmt));
    let rare = check(&mut s, sql, &stmt, &[Int(70), Int(1)]);
    assert_ne!(common, rare);
    check(&mut s, sql, &stmt, &[Null, Int(1)]);
    check(&mut s, sql, &stmt, &[Int(1), Int(1)]);
    assert_eq!(cached(&stmt).1, 3);
    for change in ["DROP INDEX items_cat", "ANALYZE items"] {
        exec(&mut s, change);
        check(&mut s, sql, &stmt, &[Int(70), Int(1)]);
        assert_eq!(cached(&stmt).1, 1);
        check(&mut s, sql, &stmt, &[Int(1), Int(1)]);
    }

    let sql = "SELECT i.id FROM items i WHERE i.id > $1 AND i.id < $2 ORDER BY i.id DESC LIMIT 7";
    let stmt = s.prepare(sql).unwrap();
    for params in [
        [Int(70), Int(2)],
        [Int(2), Int(70)],
        [Int(8), Null],
        [Int(5), Int(4)],
    ] {
        check(&mut s, sql, &stmt, &params);
        assert!(can_reuse_resolution(&stmt));
    }
    let sql = "SELECT id FROM items WHERE cat = $1 ORDER BY id LIMIT $2";
    let stmt = s.prepare(sql).unwrap();
    for params in [[Int(1), Int(2)], [Int(1), Int(5)]] {
        check(&mut s, sql, &stmt, &params);
        assert!(!can_reuse_resolution(&stmt));
    }
}

#[test]
fn key_lookup_is_planned_once() {
    let mut s = mem();
    seed(&mut s);
    let stmt = s.prepare("SELECT cat FROM items WHERE id = $1").unwrap();
    let (r1, c1) = drain(&mut s, &stmt, &[Value::Int(5)]);
    assert_eq!(r1, vec![vec![Value::Int(1)]]);
    let (sensitive, _, plan) = cached(&stmt);
    assert!(!sensitive, "a full-key equality is value-blind");
    let (r2, c2) = drain(&mut s, &stmt, &[Value::Int(900)]);
    assert_eq!(r2, vec![vec![Value::Int(900)]]);
    assert_eq!(c2, c1);
    assert_eq!(cached(&stmt).2, plan, "the value-blind plan is reused");
    // A NULL binding takes its own custom plan (a known NULL proves no row) without disturbing the
    // cached one.
    let (r3, _) = drain(&mut s, &stmt, &[Value::Null]);
    assert!(r3.is_empty());
    assert_eq!(cached(&stmt).2, plan);
}

#[test]
fn sensitive_statement_replans_and_memoizes() {
    let mut s = mem();
    seed(&mut s);
    let stmt = s.prepare("SELECT id FROM items WHERE cat = $1").unwrap();
    let (common_rows, common_cost) = drain(&mut s, &stmt, &[Value::Int(1)]);
    assert_eq!(common_rows.len(), 900);
    let (sensitive, memo, _) = cached(&stmt);
    assert!(sensitive);
    assert_eq!(memo, 1);
    let (rare_rows, rare_cost) = drain(&mut s, &stmt, &[Value::Int(70)]);
    assert_eq!(rare_rows, vec![vec![Value::Int(70)]]);
    assert_eq!(cached(&stmt).1, 2);
    // The same costs as the literal queries, each through its own plan.
    assert_eq!(
        common_cost,
        drain_sql(&mut s, "SELECT id FROM items WHERE cat = 1", &[]).1
    );
    assert_eq!(
        rare_cost,
        drain_sql(&mut s, "SELECT id FROM items WHERE cat = 70", &[]).1
    );
    // A memo hit equals fresh planning.
    let (again_rows, again_cost) = drain(&mut s, &stmt, &[Value::Int(70)]);
    assert_eq!(again_rows, rare_rows);
    assert_eq!(again_cost, rare_cost);
    assert_eq!(cached(&stmt).1, 2, "a memo hit adds nothing");
    // The memo is bounded.
    for v in 0..20 {
        drain(&mut s, &stmt, &[Value::Int(1000 + v)]);
    }
    assert!(cached(&stmt).1 <= 8);
    // A relevant estimator-input change replaces the entry and its memo.
    exec(&mut s, "INSERT INTO items VALUES (5000, 70, ARRAY['a'])");
    let (after, _) = drain(&mut s, &stmt, &[Value::Int(70)]);
    assert_eq!(after.len(), 2);
    assert_eq!(cached(&stmt).1, 1);
}

/// The classification's soundness (estimator.md §6.1, "never the reverse"): a statement classified
/// value-blind has one plan for every non-NULL binding, so its unbound EXPLAIN equals its EXPLAIN
/// with values, estimates included.
#[test]
fn value_blind_classification_is_sound() {
    let mut s = mem();
    seed(&mut s);
    exec(
        &mut s,
        "CREATE TABLE t2 (id i32 PRIMARY KEY, v i32, w text)",
    );
    exec(
        &mut s,
        "INSERT INTO t2 SELECT CAST(g AS i32), CAST(g % 7 AS i32), CAST(g AS text) \
         FROM generate_series(1, 50) AS g",
    );
    exec(&mut s, "CREATE INDEX t2_v ON t2 (v)");
    let int = Value::Int;
    let text = |t: &str| Value::Text(t.to_string());
    let cases: Vec<(&str, Vec<Value>, Option<bool>)> = vec![
        (
            "SELECT cat FROM items WHERE id = $1",
            vec![int(5)],
            Some(false),
        ),
        (
            "SELECT id FROM items WHERE cat = $1",
            vec![int(70)],
            Some(true),
        ),
        (
            "SELECT id FROM items WHERE id > $1",
            vec![int(990)],
            Some(true),
        ),
        (
            "SELECT count(*) FROM items i JOIN items j ON i.id = j.cat WHERE i.id = $1",
            vec![int(70)],
            None,
        ),
        ("SELECT * FROM t2 WHERE v = $1", vec![int(3)], Some(false)),
        ("SELECT * FROM t2 WHERE v > $1", vec![int(3)], Some(false)),
        (
            "SELECT * FROM t2 WHERE v > $1 AND v < $2",
            vec![int(5), int(1)],
            Some(true),
        ),
        (
            "SELECT * FROM t2 WHERE w = $1 OR v = $2",
            vec![text("4"), int(2)],
            None,
        ),
        (
            "SELECT * FROM t2 WHERE id = $1 AND v = $2",
            vec![int(4), int(4)],
            None,
        ),
        (
            "SELECT * FROM t2 WHERE v = $1 OR v = $2",
            vec![int(4), int(4)],
            None,
        ),
        (
            "SELECT CAST($1 AS i32) + id FROM t2 WHERE id = 3",
            vec![int(9)],
            Some(false),
        ),
        (
            "SELECT * FROM t2 WHERE v = 2 AND $1 = TRUE",
            vec![Value::Bool(false)],
            Some(true),
        ),
        (
            "SELECT * FROM t2 WHERE v BETWEEN $1 AND $2",
            vec![int(2), int(3)],
            None,
        ),
    ];
    for (sql, params, expect) in cases {
        let stmt = s.prepare(sql).unwrap();
        drain(&mut s, &stmt, &params);
        let sensitive = cached(&stmt).0;
        if let Some(expect) = expect {
            assert_eq!(sensitive, expect, "classification of {sql}");
        }
        if !sensitive {
            let unbound = rows(&mut s, &format!("EXPLAIN {sql}"), &[]);
            let bound = rows(&mut s, &format!("EXPLAIN {sql}"), &params);
            assert_eq!(unbound, bound, "{sql} is classified value-blind");
        }
    }
}

/// The partial-index prover reads a parameter premise only when the predicate mentions its operand
/// (indexes.md §9.1, estimator.md §6.1): a key lookup on a table with a partial index stays
/// value-blind, while a premise on the predicate's column makes the statement sensitive and each
/// value plans its own proof.
#[test]
fn partial_index_prover_reads_parameters() {
    let mut s = mem();
    exec(
        &mut s,
        "CREATE TABLE pp (id i32 PRIMARY KEY, amt i32, n i32)",
    );
    exec(
        &mut s,
        "INSERT INTO pp SELECT g, g % 50 - 10, g % 37 FROM generate_series(1, 400) AS g",
    );
    exec(
        &mut s,
        "INSERT INTO pp SELECT g, NULL, NULL FROM generate_series(1001, 3000) AS g",
    );
    exec(&mut s, "ANALYZE pp");
    exec(&mut s, "CREATE INDEX pp_amt_pos ON pp (n) WHERE amt > 0");
    let lookup = s.prepare("SELECT amt FROM pp WHERE id = $1").unwrap();
    drain(&mut s, &lookup, &[Value::Int(5)]);
    assert!(!cached(&lookup).0, "no predicate mentions id: value-blind");
    let stmt = s
        .prepare("SELECT id FROM pp WHERE amt > $1 AND n = 7")
        .unwrap();
    let (implied, implied_cost) = drain(&mut s, &stmt, &[Value::Int(30)]);
    assert!(cached(&stmt).0, "the prover read $1: sensitive");
    let (not_implied, full_cost) = drain(&mut s, &stmt, &[Value::Int(-5)]);
    assert_eq!(
        (implied, implied_cost),
        drain_sql(&mut s, "SELECT id FROM pp WHERE amt > 30 AND n = 7", &[])
    );
    assert_eq!(
        (not_implied, full_cost),
        drain_sql(&mut s, "SELECT id FROM pp WHERE amt > -5 AND n = 7", &[])
    );
    assert!(
        implied_cost < full_cost,
        "only the implied value uses the index"
    );
}

/// A LIMIT / OFFSET count parameter is read at plan time (grammar.md §9), so it makes the statement
/// parameter-sensitive: a prepared statement run with different counts never reuses a plan planned
/// for another count, and a memo hit returns the rows of its own binding.
#[test]
fn limit_offset_parameter_is_sensitive() {
    let mut s = mem();
    seed(&mut s);
    let stmt = s
        .prepare("SELECT id FROM items ORDER BY id LIMIT $1 OFFSET $2")
        .unwrap();
    let ids = |r: Vec<Vec<Value>>| -> Vec<i64> {
        r.into_iter()
            .map(|row| match row[0] {
                Value::Int(n) => n,
                ref v => panic!("unexpected {v:?}"),
            })
            .collect()
    };
    for _ in 0..2 {
        let (r, _) = drain(&mut s, &stmt, &[Value::Int(2), Value::Int(0)]);
        assert_eq!(ids(r), vec![1, 2]);
        let (r, _) = drain(&mut s, &stmt, &[Value::Int(3), Value::Int(10)]);
        assert_eq!(ids(r), vec![11, 12, 13]);
        let (r, _) = drain(&mut s, &stmt, &[Value::Null, Value::Int(998)]);
        assert_eq!(ids(r), vec![999, 1000]);
    }
    assert!(
        cached(&stmt).0,
        "a count parameter makes the statement sensitive"
    );
    let err = s
        .query(&stmt, &[Value::Int(-1), Value::Int(0)])
        .map(|_| ())
        .unwrap_err();
    assert_eq!(err.code(), "2201W");
}

/// A subquery in a prepared `INSERT ... VALUES` slot plans with each execution's bound value
/// (estimator.md §6.1): every run costs what its literal twin does, whichever value ran before it.
#[test]
fn insert_values_slot_subquery_plans_per_value() {
    let mut s = mem();
    seed(&mut s);
    exec(&mut s, "CREATE TABLE picked (id i32 PRIMARY KEY)");
    let stmt = s
        .prepare("INSERT INTO picked VALUES ((SELECT min(id) FROM items WHERE cat = $1))")
        .unwrap();
    let literal = |s: &mut Session, v: &str| -> i64 {
        exec(s, "DELETE FROM picked");
        let c = drain_sql(
            s,
            &format!("INSERT INTO picked VALUES ((SELECT min(id) FROM items WHERE cat = {v}))"),
            &[],
        )
        .1;
        exec(s, "DELETE FROM picked");
        c
    };
    let common = literal(&mut s, "1");
    let rare = literal(&mut s, "70");
    assert_ne!(common, rare, "the two values should plan differently");
    for _ in 0..2 {
        for (v, want) in [(1, common), (70, rare)] {
            assert_eq!(drain(&mut s, &stmt, &[Value::Int(v)]).1, want, "cat = {v}");
            exec(&mut s, "DELETE FROM picked");
        }
    }
}

#[test]
fn frequency_reuse_keeps_the_execution_binding() {
    let mut s = mem();
    seed(&mut s);
    exec(
        &mut s,
        "CREATE TABLE ints (id bigint PRIMARY KEY, tags bigint[])",
    );
    exec(
        &mut s,
        "INSERT INTO ints SELECT g, ARRAY[0,g] FROM generate_series(1,1000) AS g",
    );
    exec(&mut s, "CREATE INDEX by_tag ON ints USING gin(tags)");
    exec(&mut s, "ANALYZE ints");
    for (sql, entries) in [
        ("SELECT id FROM items WHERE cat = $1", 2),
        (
            "SELECT id FROM ints WHERE tags @> ARRAY[$1::bigint] ORDER BY id",
            2,
        ),
        (
            "SELECT id FROM ints WHERE tags && ARRAY[$1::bigint] ORDER BY id",
            2,
        ),
        (
            "SELECT id FROM ints WHERE tags @> ARRAY[$1::bigint] ORDER BY id LIMIT $1",
            8,
        ),
        ("SELECT id FROM items WHERE cat = $1 AND $1 < 560", 8),
    ] {
        let stmt = s.prepare(sql).unwrap();
        for v in [510, 520, 530, 540, 550, 560, 570, 580, 590, 600] {
            let bound = [Value::Int(v)];
            assert_eq!(drain(&mut s, &stmt, &bound), drain_sql(&mut s, sql, &bound));
        }
        assert_eq!(cached(&stmt).1, entries, "{sql}");
        for v in [Value::Int(0), Value::Int(1), Value::Null, Value::Int(520)] {
            let bound = [v];
            assert_eq!(drain(&mut s, &stmt, &bound), drain_sql(&mut s, sql, &bound));
        }
    }
}
