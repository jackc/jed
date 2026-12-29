//! Change notifications — `Database::data_version` and the commit hook
//! (spec/design/change-notifications.md). A host-API surface the corpus cannot reach (api.md is a
//! per-core surface, conformance.md §1.2). One process opens a file once, so other processes'
//! commits are the process corpus's `change_notifications.process.toml`. Mirrors impl/go/notify_test.go and
//! impl/ts/tests/change_notifications.test.ts.

use std::sync::{Arc, Mutex};

use jed::{
    AttachSource, CommitEvent, CreateOptions, Database, MemoryOptions, OpenOptions, SessionOptions,
};

/// An event as one line: `database txid tables [schema]`, `?` for unknown tables.
fn render(e: &CommitEvent) -> String {
    let tables = match &e.tables {
        Some(t) if t.is_empty() => "-".to_string(),
        Some(t) => t.join(","),
        None => "?".to_string(),
    };
    let schema = if e.schema_changed { " schema" } else { "" };
    format!("{} {} {}{}", e.database, e.txid, tables, schema)
}

/// Install a recording hook; the returned log drains with `take`.
fn record(db: &Database) -> Arc<Mutex<Vec<String>>> {
    let log = Arc::new(Mutex::new(Vec::new()));
    let sink = Arc::clone(&log);
    db.set_commit_hook(Some(Arc::new(move |e: &CommitEvent| {
        sink.lock().unwrap().push(render(e));
    })));
    log
}

fn take(log: &Arc<Mutex<Vec<String>>>) -> Vec<String> {
    std::mem::take(&mut *log.lock().unwrap())
}

fn memory() -> Database {
    Database::create_memory(MemoryOptions::default()).expect("create")
}

#[test]
fn commits_report_their_tables() {
    let db = memory();
    db.execute("CREATE TABLE t (id i64 PRIMARY KEY, v i64)", &[])
        .unwrap();
    db.execute(
        "CREATE TABLE u (id i64 PRIMARY KEY, t_id i64 REFERENCES t ON DELETE CASCADE)",
        &[],
    )
    .unwrap();
    db.execute("CREATE SEQUENCE s", &[]).unwrap();
    let base = db.data_version("main").unwrap();
    let log = record(&db);

    db.execute("INSERT INTO t VALUES (1, 1), (2, 2)", &[])
        .unwrap();
    db.execute("INSERT INTO u VALUES (10, 1)", &[]).unwrap();
    // A zero-row delete is an unchanged commit: no event, no new version.
    db.execute("DELETE FROM t WHERE id = 99", &[]).unwrap();
    // Assigning a row its own value still rewrites it.
    db.execute("UPDATE t SET v = v WHERE id = 2", &[]).unwrap();
    // A foreign-key cascade changes the referencing table too.
    db.execute("DELETE FROM t WHERE id = 1", &[]).unwrap();
    // A catalog-only change lists no table.
    db.execute("CREATE INDEX t_v ON t (v)", &[]).unwrap();
    // A sequence-only commit lists nothing.
    db.query("SELECT nextval('s')", &[]).unwrap().count();
    db.execute("ALTER TABLE u RENAME TO w", &[]).unwrap();
    db.execute("DROP TABLE w", &[]).unwrap();
    db.execute("DELETE FROM t", &[]).unwrap();
    assert_eq!(
        take(&log),
        vec![
            format!("main {} t", base + 1),
            format!("main {} u", base + 2),
            format!("main {} t", base + 3),
            format!("main {} t,u", base + 4),
            format!("main {} - schema", base + 5),
            format!("main {} -", base + 6),
            format!("main {} u,w schema", base + 7),
            format!("main {} w schema", base + 8),
            format!("main {} t", base + 9),
        ]
    );
    assert_eq!(db.data_version("main").unwrap(), base + 9);
}

#[test]
fn truncate_lists_the_tables_that_held_rows() {
    let db = memory();
    db.attach("a", AttachSource::memory(), false).unwrap();
    for sql in [
        "CREATE TABLE t (id i64 PRIMARY KEY, v i64)",
        "CREATE TABLE u (id serial PRIMARY KEY, t_id i64 REFERENCES t)",
        "CREATE TABLE e (id i64 PRIMARY KEY)",
        "CREATE TABLE a.t (id i64 PRIMARY KEY)",
        "INSERT INTO t VALUES (1, 1)",
        "INSERT INTO u (t_id) VALUES (1)",
        "INSERT INTO a.t VALUES (1)",
    ] {
        db.execute(sql, &[]).unwrap();
    }
    let base = db.data_version("main").unwrap();
    let attached = db.data_version("a").unwrap();
    let log = record(&db);
    // An empty table is not a changed one, and emptying only empty tables is an unchanged commit.
    db.execute("TRUNCATE e", &[]).unwrap();
    // CASCADE's table is listed; no schema change.
    db.execute("TRUNCATE t, e CASCADE", &[]).unwrap();
    db.execute("TRUNCATE t CASCADE", &[]).unwrap();
    // A sequence-only commit lists nothing.
    db.execute("TRUNCATE u RESTART IDENTITY", &[]).unwrap();
    db.execute("TRUNCATE a.t", &[]).unwrap();
    assert_eq!(
        take(&log),
        vec![
            format!("main {} t,u", base + 1),
            format!("main {} -", base + 2),
            format!("a {} t", attached + 1),
        ]
    );
}

#[test]
fn sequence_ddl_changes_the_schema_and_its_counter_does_not() {
    let db = memory();
    let base = db.data_version("main").unwrap();
    let log = record(&db);
    db.execute("CREATE SEQUENCE s", &[]).unwrap();
    db.query("SELECT nextval('s')", &[]).unwrap().count();
    db.query("SELECT setval('s', 10)", &[]).unwrap().count();
    db.execute("ALTER SEQUENCE s RESTART", &[]).unwrap();
    db.execute("ALTER SEQUENCE s INCREMENT BY 2", &[]).unwrap();
    db.execute("ALTER SEQUENCE s RENAME TO s2", &[]).unwrap();
    db.execute("DROP SEQUENCE s2", &[]).unwrap();
    assert_eq!(
        take(&log),
        vec![
            format!("main {} - schema", base + 1),
            format!("main {} -", base + 2),
            format!("main {} -", base + 3),
            format!("main {} -", base + 4),
            format!("main {} - schema", base + 5),
            format!("main {} - schema", base + 6),
            format!("main {} - schema", base + 7),
        ]
    );
}

#[test]
fn a_block_reports_once_and_a_rollback_not_at_all() {
    let db = memory();
    db.execute("CREATE TABLE b (id i64 PRIMARY KEY)", &[])
        .unwrap();
    db.execute("CREATE TABLE a (id i64 PRIMARY KEY)", &[])
        .unwrap();
    let base = db.data_version("main").unwrap();
    let log = record(&db);
    let mut s = db.session(SessionOptions::default()).unwrap();
    s.execute("BEGIN READ WRITE", &[]).map(|_| ()).unwrap();
    s.execute("INSERT INTO b VALUES (1)", &[]).unwrap();
    s.execute("INSERT INTO a VALUES (1)", &[]).unwrap();
    s.execute("CREATE TABLE c (id i64 PRIMARY KEY)", &[])
        .unwrap();
    // Nothing is delivered while the block is open.
    assert!(take(&log).is_empty());
    s.commit().unwrap();
    assert_eq!(take(&log), vec![format!("main {} a,b,c schema", base + 1)]);

    s.execute("BEGIN READ WRITE", &[]).map(|_| ()).unwrap();
    s.execute("INSERT INTO a VALUES (2)", &[]).unwrap();
    s.rollback().unwrap();
    // A writable CTE and an empty block.
    s.execute(
        "WITH x AS (INSERT INTO a VALUES (3) RETURNING id) INSERT INTO b SELECT id FROM x",
        &[],
    )
    .unwrap();
    s.execute("BEGIN READ WRITE", &[]).map(|_| ()).unwrap();
    s.commit().unwrap();
    assert_eq!(take(&log), vec![format!("main {} a,b", base + 2)]);
    assert_eq!(db.data_version("main").unwrap(), base + 2);
}

#[test]
fn main_and_an_attachment_commit_together() {
    let db = memory();
    db.attach("aux", AttachSource::memory(), false).unwrap();
    db.execute("CREATE TABLE t (id i64 PRIMARY KEY)", &[])
        .unwrap();
    db.execute("CREATE TABLE aux.x (id i64 PRIMARY KEY)", &[])
        .unwrap();
    let main = db.data_version("main").unwrap();
    let aux = db.data_version("aux").unwrap();
    let log = record(&db);
    db.update(|tx| {
        tx.execute("INSERT INTO aux.x VALUES (1)", &[])?;
        tx.execute("INSERT INTO t VALUES (1)", &[])?;
        Ok(())
    })
    .unwrap();
    db.execute("INSERT INTO aux.x VALUES (2)", &[]).unwrap();
    assert_eq!(
        take(&log),
        vec![
            format!("main {} t", main + 1),
            format!("aux {} x", aux + 1),
            format!("aux {} x", aux + 2),
        ]
    );
    assert_eq!(db.data_version("aux").unwrap(), aux + 2);
    assert_eq!(db.data_version("temp").unwrap_err().code(), "42704");
    assert_eq!(db.data_version("nope").unwrap_err().code(), "42704");
    db.detach("aux").unwrap();
    assert_eq!(db.data_version("aux").unwrap_err().code(), "42704");
}

#[test]
fn a_hook_may_commit_and_its_events_follow() {
    let db = memory();
    db.execute("CREATE TABLE t (id i64 PRIMARY KEY)", &[])
        .unwrap();
    db.execute("CREATE TABLE audit (n i64)", &[]).unwrap();
    let base = db.data_version("main").unwrap();
    let log = Arc::new(Mutex::new(Vec::new()));
    let sink = Arc::clone(&log);
    let inner = db.clone();
    db.set_commit_hook(Some(Arc::new(move |e: &CommitEvent| {
        sink.lock().unwrap().push(render(e));
        if e.tables.as_deref() == Some(&["t".to_string()][..]) {
            inner.execute("INSERT INTO audit VALUES (1)", &[]).unwrap();
            // Delivered after this hook returns, not inside it.
            assert_eq!(sink.lock().unwrap().len(), 1);
        }
    })));
    db.execute("INSERT INTO t VALUES (1)", &[]).unwrap();
    assert_eq!(
        take(&log),
        vec![
            format!("main {} t", base + 1),
            format!("main {} audit", base + 2)
        ]
    );
}

#[test]
fn replacing_and_removing_the_hook() {
    let db = memory();
    db.execute("CREATE TABLE t (id i64 PRIMARY KEY)", &[])
        .unwrap();
    let first = record(&db);
    db.execute("INSERT INTO t VALUES (1)", &[]).unwrap();
    let second = record(&db);
    db.execute("INSERT INTO t VALUES (2)", &[]).unwrap();
    db.set_commit_hook(None);
    db.execute("INSERT INTO t VALUES (3)", &[]).unwrap();
    // Each hook saw only the commits made while it was installed.
    assert_eq!(take(&first).len(), 1);
    assert_eq!(take(&second).len(), 1);
}

#[test]
fn compaction_is_not_reported() {
    let path = std::path::PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("notify-{}-compact.jed", std::process::id()));
    let _ = std::fs::remove_file(&path);
    let db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                skip_fsync: true,
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    db.execute("CREATE TABLE t (id i64 PRIMARY KEY)", &[])
        .unwrap();
    let base = db.data_version("main").unwrap();
    let log = record(&db);
    db.execute("INSERT INTO t VALUES (1)", &[]).unwrap();
    db.compact("main").unwrap();
    // The compaction advances the version but is no commit the hook hears of.
    assert_eq!(db.data_version("main").unwrap(), base + 2);
    db.execute("INSERT INTO t VALUES (2)", &[]).unwrap();
    assert_eq!(
        take(&log),
        vec![
            format!("main {} t", base + 1),
            format!("main {} t", base + 3)
        ]
    );
    db.close().unwrap();
    let _ = std::fs::remove_file(&path);
}
