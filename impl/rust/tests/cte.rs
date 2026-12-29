//! Common table expressions — `WITH [RECURSIVE] name [(cols)] AS [NOT] MATERIALIZED (query) [, …]
//! <query>` (spec/design/cte.md, spec/design/recursive-cte.md). The row/name/error assertions and
//! the inline/materialize cost contract live in the shared conformance corpus
//! (spec/conformance/suites/cte/*.test). What remains here is what the corpus cannot express: the
//! MATERIALIZED / NOT MATERIALIZED hint cost split (43/41), and — for `WITH RECURSIVE` — the
//! cost-ceiling termination of a non-terminating recursion (`54P01`, a host-API `max_cost`) and the
//! inert materialization hint.

use jed::{Database, MemoryOptions, Session, SessionOptions};

fn db_with(stmts: &[&str]) -> Session {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    for s in stmts {
        db.query_outcome(s, &[])
            .unwrap_or_else(|e| panic!("setup {s:?}: {}", e.message()));
    }
    db
}

fn cost(db: &mut Session, sql: &str) -> i64 {
    db.query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()))
        .cost()
}

/// A 3-row, single-node table `t(id, n)` = {(1,10),(2,20),(3,30)}.
fn t3() -> Session {
    db_with(&[
        "CREATE TABLE t (id i32 PRIMARY KEY, n i32)",
        "INSERT INTO t VALUES (1, 10), (2, 20), (3, 30)",
    ])
}

#[test]
fn materialized_hint_forces_buffering() {
    let mut db = t3();
    // MATERIALIZED forces a single-reference CTE to buffer: body once (7) + 9 scan + 24 order + 3
    // row_produced = 43.
    assert_eq!(
        cost(
            &mut db,
            "WITH c AS MATERIALIZED (SELECT id FROM t) SELECT id FROM c ORDER BY id"
        ),
        43
    );
    // NOT MATERIALIZED forces a two-reference CTE to inline (each reference re-runs the body): two
    // bodies (2x7) + 9 nested pairs (2x9) + 9 row_produced = 41 (vs the materialized 52).
    assert_eq!(
        cost(
            &mut db,
            "WITH c AS NOT MATERIALIZED (SELECT id FROM t) SELECT a.id, b.id FROM c a CROSS JOIN c b"
        ),
        41
    );
}

/// A non-terminating recursion (`UNION ALL` with no stopping predicate) is bounded by the cost
/// ceiling. Each iteration is cheap (a 1-row working table), so this trips `54P01` ONLY through the
/// CONTINUOUS cross-iteration meter (recursive-cte.md §5) — the untrusted-query safety mechanism
/// doing real work. A per-iteration meter would never fire here, so the corpus cannot express it.
#[test]
fn recursive_unbounded_aborts_at_cost_ceiling() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    db.set_max_cost(crate::Limit::At(1000)).unwrap();
    let err = db
        .query_outcome(
            "WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM c) SELECT n FROM c",
            &[],
        )
        .expect_err("an unbounded recursion must abort, not loop forever");
    assert_eq!(err.code(), "54P01", "got {}", err.message());
}

/// A recursion whose total cost fits under the ceiling runs to completion (the ceiling bounds the
/// *actual* accrued cost, not a per-iteration figure).
#[test]
fn recursive_under_ceiling_succeeds() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    // The 5-row counter accrues 49 (the corpus cost contract); a ceiling above it lets it through.
    db.set_max_cost(crate::Limit::At(1000)).unwrap();
    let r = db.query_outcome("WITH RECURSIVE c(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM c WHERE n < 5) SELECT n FROM c", &[])
    .expect("a terminating recursion under the ceiling must succeed");
    assert_eq!(r.cost(), 49);
}

/// A recursive CTE is ALWAYS materialized — `NOT MATERIALIZED` is inert (recursive-cte.md §1), so a
/// single-reference recursive CTE still iterates to a fixpoint rather than inlining its body.
#[test]
fn recursive_hint_is_inert() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    for hint in ["", "MATERIALIZED ", "NOT MATERIALIZED "] {
        let sql = format!(
            "WITH RECURSIVE c(n) AS {hint}(SELECT 1 UNION ALL SELECT n + 1 FROM c WHERE n < 3) SELECT n FROM c ORDER BY n"
        );
        let r = db
            .query_outcome(&sql, &[])
            .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()));
        // Three rows regardless of the hint; the recursive cost is identical (the hint is ignored).
        match r {
            jed::Outcome::Query { rows, cost, .. } => {
                assert_eq!(rows.len(), 3, "hint {hint:?}");
                assert_eq!(cost, 53, "hint {hint:?} cost");
            }
            _ => panic!("expected a query result"),
        }
    }
}
