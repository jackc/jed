//! Enum types (spec/design/enum.md): what the corpus cannot express — `ALTER TYPE … ADD VALUE` over a
//! demand-paged file whose leaves were faulted under the old label table, across a reopen, inside a
//! rolled-back transaction, against a prepared plan cached before the label existed, and the
//! sort-key exhaustion bound (`54000`) after well over a thousand insertions at one position.

use jed::value::Value;
use jed::{CreateOptions, Database, MemoryOptions, OpenOptions, Outcome, Session, SessionOptions};

fn run(db: &mut Session, sql: &str) {
    db.query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql}: {}", e.message()));
}

fn err(db: &mut Session, sql: &str) -> String {
    db.query_outcome(sql, &[])
        .err()
        .unwrap_or_else(|| panic!("{sql}: expected an error"))
        .code()
        .to_string()
}

fn query(db: &mut Session, sql: &str) -> Vec<Vec<String>> {
    match db
        .query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql}: {}", e.message()))
    {
        Outcome::Query { rows, .. } => rows
            .iter()
            .map(|r| r.iter().map(|v| v.render()).collect())
            .collect(),
        other => panic!("{sql}: expected a query result, got {other:?}"),
    }
}

fn tmp(name: &str) -> std::path::PathBuf {
    std::env::temp_dir().join(format!("jed-enum-{}-{name}.jed", std::process::id()))
}

fn remove_db(path: &std::path::Path) {
    let _ = std::fs::remove_file(path);
    let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));
}

fn open(path: &std::path::Path) -> Session {
    Database::open_with_options(
        path,
        OpenOptions {
            skip_fsync: true,
            ..OpenOptions::default()
        },
    )
    .unwrap()
    .session(SessionOptions::default())
    .unwrap()
}

/// A multi-leaf table of enum keys and values, faulted from disk under the original label table,
/// takes a label added between two existing ones — in a key, a value, an array element, and a
/// composite field — and reads back in declaration order, before and after a reopen.
#[test]
fn add_value_over_a_demand_paged_file() {
    let path = tmp("paged");
    remove_db(&path);
    {
        let mut db = Database::create(
            &path,
            CreateOptions {
                page_size: 256,
                open: OpenOptions {
                    skip_fsync: true,
                    ..Default::default()
                },
                ..Default::default()
            },
        )
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
        run(&mut db, "CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')");
        run(&mut db, "CREATE TYPE note AS (m mood, n i32)");
        run(
            &mut db,
            "CREATE TABLE t (id i32 PRIMARY KEY, m mood, ms mood[], nt note)",
        );
        run(&mut db, "CREATE TABLE k (m mood PRIMARY KEY, id i32)");
        for i in 0..60 {
            let m = ["sad", "ok", "happy"][i % 3];
            run(
                &mut db,
                &format!("INSERT INTO t VALUES ({i}, '{m}', '{{{m},sad}}', ROW('{m}', {i}))"),
            );
        }
        run(
            &mut db,
            "INSERT INTO k VALUES ('sad', 1), ('ok', 2), ('happy', 3)",
        );
    }
    {
        let mut db = open(&path);
        // Fault every leaf under the original label table.
        assert_eq!(
            query(&mut db, "SELECT count(*) FROM t WHERE m = 'ok'"),
            vec![vec!["20"]]
        );
        run(&mut db, "ALTER TYPE mood ADD VALUE 'meh' BEFORE 'ok'");
        run(
            &mut db,
            "INSERT INTO t VALUES (100, 'meh', '{meh,ok}', ROW('meh', 100))",
        );
        run(&mut db, "INSERT INTO k VALUES ('meh', 4)");
        run(&mut db, "UPDATE t SET m = 'meh' WHERE id = 1");
        assert_eq!(
            query(&mut db, "SELECT m, id FROM k ORDER BY m"),
            vec![
                vec!["sad", "1"],
                vec!["meh", "4"],
                vec!["ok", "2"],
                vec!["happy", "3"]
            ]
        );
        assert_eq!(
            query(
                &mut db,
                "SELECT id, m, ms, nt FROM t WHERE m BETWEEN 'sad' AND 'meh' AND id IN (0, 1, 100) ORDER BY m, id"
            ),
            vec![
                vec!["0", "sad", "{sad,sad}", "(sad,0)"],
                vec!["1", "meh", "{ok,sad}", "(ok,1)"],
                vec!["100", "meh", "{meh,ok}", "(meh,100)"]
            ]
        );
    }
    {
        let mut db = open(&path);
        assert_eq!(
            query(&mut db, "SELECT enum_range(NULL::mood)"),
            vec![vec!["{sad,meh,ok,happy}"]]
        );
        assert_eq!(
            query(&mut db, "SELECT count(*) FROM t WHERE m < 'ok'"),
            vec![vec!["22"]]
        );
        assert_eq!(
            query(&mut db, "SELECT ms FROM t WHERE id = 100"),
            vec![vec!["{meh,ok}"]]
        );
    }
    remove_db(&path);
}

/// `ADD VALUE` is transactional DDL: rolled back, the label is gone again; inside the transaction it
/// is usable at once (enum.md §1.1, the ledgered divergence from PostgreSQL's 55P04).
#[test]
fn add_value_rolls_back() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    run(&mut db, "CREATE TYPE mood AS ENUM ('sad', 'happy')");
    run(&mut db, "CREATE TABLE t (m mood PRIMARY KEY)");
    run(&mut db, "BEGIN");
    run(&mut db, "ALTER TYPE mood ADD VALUE 'ok' AFTER 'sad'");
    run(&mut db, "INSERT INTO t VALUES ('ok'), ('happy')");
    assert_eq!(
        query(&mut db, "SELECT m FROM t ORDER BY m"),
        vec![vec!["ok"], vec!["happy"]]
    );
    run(&mut db, "ROLLBACK");
    assert_eq!(err(&mut db, "SELECT 'ok'::mood"), "22P02");
    assert!(query(&mut db, "SELECT m FROM t").is_empty());
    assert_eq!(
        query(&mut db, "SELECT enum_range(NULL::mood)"),
        vec![vec!["{sad,happy}"]]
    );
}

/// A prepared statement planned before `ADD VALUE` re-plans against the new label table: the
/// catalog generation moved, and a bound text parameter reads by `enum_in`.
#[test]
fn prepared_plan_sees_an_added_label() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    run(&mut db, "CREATE TYPE mood AS ENUM ('sad', 'happy')");
    run(&mut db, "CREATE TABLE t (id i32 PRIMARY KEY, m mood)");
    let ins = db.prepare("INSERT INTO t VALUES ($1, $2)").unwrap();
    let sel = db
        .prepare("SELECT id FROM t WHERE m = $1 ORDER BY id")
        .unwrap();
    db.execute(&ins, &[Value::Int(1), Value::Text("sad".into())])
        .unwrap();
    let e = db
        .execute(&ins, &[Value::Int(2), Value::Text("ok".into())])
        .unwrap_err();
    assert_eq!(e.code(), "22P02");
    run(&mut db, "ALTER TYPE mood ADD VALUE 'ok' BEFORE 'happy'");
    db.execute(&ins, &[Value::Int(2), Value::Text("ok".into())])
        .unwrap();
    let rows: Vec<Vec<Value>> = db
        .query(&sel, &[Value::Text("ok".into())])
        .unwrap()
        .map(|r| r.map(jed::Row::into_values))
        .collect::<jed::Result<Vec<_>>>()
        .unwrap();
    assert_eq!(rows, vec![vec![Value::Int(2)]]);
    // An enum result reads as its label through the ergonomic host surface.
    let label: String =
        jed::FromValue::from_value(&query_values(&mut db, "SELECT m FROM t WHERE id = 2")[0][0])
            .unwrap();
    assert_eq!(label, "ok");
}

fn query_values(db: &mut Session, sql: &str) -> Vec<Vec<Value>> {
    match db.query_outcome(sql, &[]).unwrap() {
        Outcome::Query { rows, .. } => rows,
        other => panic!("{sql}: expected a query result, got {other:?}"),
    }
}

/// Repeated insertion at one position lengthens the new keys by about one byte per seven labels;
/// past 255 bytes `ADD VALUE` is `54000` and changes nothing (enum.md §3).
#[test]
fn sort_key_exhaustion_is_54000() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    run(&mut db, "CREATE TYPE e AS ENUM ('a', 'b')");
    let mut added = 0;
    loop {
        match db.query_outcome(&format!("ALTER TYPE e ADD VALUE 'x{added}' AFTER 'a'"), &[]) {
            Ok(_) => added += 1,
            Err(e) => {
                assert_eq!(e.code(), "54000");
                break;
            }
        }
        assert!(added < 5000, "the sort key never ran out");
    }
    assert!(added > 1000, "only {added} insertions fit");
    // The rejected label was not added; the type still orders correctly.
    assert_eq!(err(&mut db, &format!("SELECT 'x{added}'::e")), "22P02");
    assert_eq!(
        query(&mut db, "SELECT enum_first(NULL::e), enum_last(NULL::e)"),
        vec![vec!["a", "b"]]
    );
    assert_eq!(
        query(&mut db, "SELECT 'x0'::e > 'x1'::e AND 'x1'::e > 'a'::e"),
        vec![vec!["true"]]
    );
}

/// A view that outputs an enum depends on the type (enum.md §4, views.md §6): `DROP TYPE` is 2BP01,
/// and `CASCADE` drops the view. A column retyped from text to an enum reads every value by
/// `enum_in` and keeps its default as the label's expression default; retyped back, the labels render.
#[test]
fn view_dependency_and_retype() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    run(&mut db, "CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')");
    run(&mut db, "CREATE VIEW v AS SELECT 'ok'::mood AS m");
    assert_eq!(err(&mut db, "DROP TYPE mood"), "2BP01");
    run(&mut db, "DROP TYPE mood CASCADE");
    assert_eq!(err(&mut db, "SELECT * FROM v"), "42P01");

    run(&mut db, "CREATE TYPE mood AS ENUM ('sad', 'ok', 'happy')");
    run(
        &mut db,
        "CREATE TABLE t (id i32 PRIMARY KEY, m text DEFAULT 'ok')",
    );
    run(&mut db, "INSERT INTO t VALUES (1, 'happy'), (2, 'sad')");
    run(&mut db, "ALTER TABLE t ALTER COLUMN m TYPE mood");
    run(&mut db, "INSERT INTO t (id) VALUES (3)");
    assert_eq!(
        query(&mut db, "SELECT id, m FROM t ORDER BY m"),
        vec![vec!["2", "sad"], vec!["3", "ok"], vec!["1", "happy"]]
    );
    assert_eq!(
        query(
            &mut db,
            "SELECT type, column_default FROM jed_columns WHERE table_name = 't' AND name = 'm'"
        ),
        vec![vec!["mood", "'ok'"]]
    );
    assert_eq!(err(&mut db, "INSERT INTO t VALUES (4, 'meh')"), "22P02");
    assert_eq!(
        err(&mut db, "ALTER TABLE t ALTER COLUMN id TYPE mood"),
        "42846"
    );
    run(&mut db, "ALTER TABLE t ALTER COLUMN m TYPE text");
    assert_eq!(
        query(&mut db, "SELECT m FROM t ORDER BY m"),
        vec![vec!["happy"], vec!["ok"], vec!["sad"]]
    );
}
