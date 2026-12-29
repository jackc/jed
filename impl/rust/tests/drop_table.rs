//! DROP TABLE — remove a table (its definition + all its rows) from the catalog. The
//! inverse of CREATE TABLE: a missing table is 42P01 (or a no-op under IF EXISTS)
//! (spec/design/grammar.md §13). These cover the single-table internals (catalog/row-store
//! removal, re-create-after-drop, case-insensitivity); the IF EXISTS, multi-table
//! (`DROP TABLE a, b`), and CASCADE/RESTRICT behaviors all agree with PostgreSQL and live in
//! the corpus (suites/ddl/drop_table.test).

use jed::{Database, MemoryOptions, Outcome, Session, SessionOptions};

fn run(db: &mut Session, sql: &str) -> jed::Result<Outcome> {
    db.query_outcome(sql, &[])
}

#[test]
fn drop_removes_table_and_rows() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, v i16)").unwrap();
    run(&mut db, "INSERT INTO t VALUES (1, 10), (2, 20)").unwrap();
    assert!(db.table("t").is_some());

    let out = run(&mut db, "DROP TABLE t").unwrap();
    assert_eq!(
        out,
        Outcome::Statement {
            cost: 0,
            rows_affected: None
        }
    );
    assert!(db.table("t").is_none(), "catalog entry gone");
    assert!(db.rows_in_key_order("t").is_none(), "row store gone");
}

#[test]
fn name_is_free_to_recreate_after_drop() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, v i16)").unwrap();
    run(&mut db, "INSERT INTO t VALUES (1, 10)").unwrap();
    run(&mut db, "DROP TABLE t").unwrap();
    // Re-create the freed name with a different shape; the new table starts empty.
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, w i64)").unwrap();
    assert_eq!(db.rows_in_key_order("t").unwrap().len(), 0);
    assert_eq!(db.table("t").unwrap().columns[1].name, "w");
}

#[test]
fn drop_is_case_insensitive() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    run(&mut db, "create table T (id i32 primary key)").unwrap();
    run(&mut db, "DROP TABLE t").unwrap();
    assert!(db.table("t").is_none());
}

#[test]
fn drop_leaves_other_tables_intact() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    run(&mut db, "CREATE TABLE a (id i32 PRIMARY KEY)").unwrap();
    run(&mut db, "CREATE TABLE b (id i32 PRIMARY KEY)").unwrap();
    run(&mut db, "INSERT INTO b VALUES (2)").unwrap();
    run(&mut db, "DROP TABLE a").unwrap();
    assert!(db.table("a").is_none());
    assert!(db.table("b").is_some());
    assert_eq!(db.rows_in_key_order("b").unwrap().len(), 1);
}

#[test]
fn syntax_errors_are_reported() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    // A bare DROP TABLE with no name.
    assert_eq!(run(&mut db, "DROP TABLE").unwrap_err().code(), "42601");
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY)").unwrap();
    // Trailing input after the table name.
    assert_eq!(
        run(&mut db, "DROP TABLE t extra").unwrap_err().code(),
        "42601"
    );
    // DROP INDEX is its own statement now (spec/design/indexes.md §2): a missing index is
    // 42704, not a syntax error; so is DROP VIEW (a missing view is 42P01, views.md §1), and so is
    // DROP FUNCTION (builtin-registration.md D12a: a missing function is 42883). DROP of any other
    // object kind is still unparsed.
    assert_eq!(run(&mut db, "DROP INDEX x").unwrap_err().code(), "42704");
    assert_eq!(run(&mut db, "DROP VIEW v").unwrap_err().code(), "42P01");
    assert_eq!(run(&mut db, "DROP FUNCTION f").unwrap_err().code(), "42883");
    assert_eq!(
        run(&mut db, "DROP TRIGGER g ON t").unwrap_err().code(),
        "42601"
    );
}

// Two bare unique indexes cover one foreign key's referenced set: either may go alone, but one
// DROP INDEX naming both would leave the key's probe without an index (constraints.md §5.5).
#[test]
fn drop_index_list_keeps_a_foreign_key_covered() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    run(&mut db, "CREATE TABLE p (id i32 PRIMARY KEY, k i32)").unwrap();
    run(&mut db, "CREATE UNIQUE INDEX u1 ON p (k)").unwrap();
    run(&mut db, "CREATE UNIQUE INDEX u2 ON p (k)").unwrap();
    run(
        &mut db,
        "CREATE TABLE c (id i32 PRIMARY KEY, k i32 REFERENCES p (k))",
    )
    .unwrap();
    let e = run(&mut db, "DROP INDEX u1, u2").unwrap_err();
    assert_eq!(e.code(), "2BP01");
    run(&mut db, "DROP INDEX u1").unwrap();
    assert_eq!(run(&mut db, "DROP INDEX u2").unwrap_err().code(), "2BP01");
}

// A DROP INDEX list of a session that may only run temp DDL reaches no persistent index
// (temp-tables.md §5).
#[test]
fn drop_index_list_needs_both_ddl_gates_when_mixed() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, a i32)").unwrap();
    run(&mut db, "CREATE INDEX ti ON t (a)").unwrap();
    run(&mut db, "CREATE TEMP TABLE s (id i32 PRIMARY KEY, a i32)").unwrap();
    run(&mut db, "CREATE INDEX si ON s (a)").unwrap();
    db.set_allow_ddl(false);
    db.set_allow_temp_ddl(true);
    let e = run(&mut db, "DROP INDEX si, ti").unwrap_err();
    assert_eq!(e.code(), "42501");
    run(&mut db, "DROP INDEX si").unwrap();
    db.set_allow_ddl(true);
    run(&mut db, "DROP INDEX ti").unwrap();
}
