//! boolean ⇄ i32 casts (spec/types/casts.toml, spec/design/types.md §9). The behavior is
//! oracle-checked in `suites/cast/bool_int.test`, and the pairs with no cast (bool ⇄ i16 / i64, a
//! literal beyond i32, `42846` as PostgreSQL) in `suites/cast/missing_cast.test`; this file keeps a
//! per-core smoke check of the headline directions.

use jed::value::Value;
use jed::{Database, MemoryOptions, Outcome, Session, SessionOptions};

fn one(db: &mut Session, sql: &str) -> Value {
    match db.query_outcome(sql, &[]).unwrap() {
        Outcome::Query { rows, .. } => rows[0][0].clone(),
        other => panic!("expected query, got {other:?}"),
    }
}

/// The headline directions still work here (a quick per-core smoke check alongside the divergences;
/// the exhaustive behavior is in the corpus). true→1, false→0, 0→false, nonzero→true, NULL→NULL.
#[test]
fn bool_i32_round_trip_smoke() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    assert_eq!(one(&mut db, "SELECT CAST(TRUE AS i32)"), Value::Int(1));
    assert_eq!(one(&mut db, "SELECT FALSE::int"), Value::Int(0));
    assert_eq!(
        one(&mut db, "SELECT CAST(0 AS boolean)"),
        Value::Bool(false)
    );
    assert_eq!(one(&mut db, "SELECT (-7)::boolean"), Value::Bool(true));
    assert_eq!(one(&mut db, "SELECT CAST(NULL AS boolean)"), Value::Null);
    // chains compose the two directions
    assert_eq!(one(&mut db, "SELECT 7::boolean::int"), Value::Int(1));
}
