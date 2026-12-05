//! Phase 7: the formal host API (spec/design/api.md) — open/create/commit/close a database
//! file, prepare/execute/query, the `Rows` cursor, and the structured-error surface. Files are
//! written under Cargo's per-test temp dir (`CARGO_TARGET_TMPDIR`), never the repo tree.

use std::path::PathBuf;

use jed::value::Value;
use jed::{CreateOptions, Database, MemoryOptions, OpenOptions, Outcome, SessionOptions};

fn tmp(name: &str) -> PathBuf {
    PathBuf::from(env!("CARGO_TARGET_TMPDIR")).join(name)
}

#[test]
fn create_commit_reopen_round_trips() {
    let path = tmp("round_trip.jed");
    let _ = std::fs::remove_file(&path);

    let mut db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                skip_fsync: true,
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap()
    .session(SessionOptions::default());
    assert_eq!(db.txid(), 1); // the initial empty image is committed at create
    db.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY, v i32)", &[])
        .unwrap();
    db.query_outcome("INSERT INTO t VALUES (1, 10), (2, 20)", &[])
        .unwrap();
    db.commit().unwrap();
    let after_commit = db.txid();
    drop(db);

    let mut db = Database::open_with_options(
        &path,
        OpenOptions {
            skip_fsync: true,
            ..OpenOptions::default()
        },
    )
    .unwrap()
    .session(SessionOptions::default());
    assert_eq!(db.txid(), after_commit);
    match db.query_outcome("SELECT id, v FROM t", &[]).unwrap() {
        Outcome::Query { rows, .. } => assert_eq!(
            rows,
            vec![
                vec![Value::Int(1), Value::Int(10)],
                vec![Value::Int(2), Value::Int(20)],
            ]
        ),
        _ => panic!("expected a query"),
    }
}

#[test]
fn open_missing_file_is_58p01() {
    let path = tmp("does_not_exist.jed");
    let _ = std::fs::remove_file(&path);
    assert_eq!(Database::open(&path).err().unwrap().code(), "58P01");
}

#[test]
fn create_over_existing_file_is_58p02() {
    let path = tmp("already_here.jed");
    let _ = std::fs::remove_file(&path);
    Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                skip_fsync: true,
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap()
    .session(SessionOptions::default());
    assert_eq!(
        Database::create(
            &path,
            CreateOptions {
                open: OpenOptions {
                    skip_fsync: true,
                    ..Default::default()
                },
                ..Default::default()
            },
        )
        .err()
        .unwrap()
        .code(),
        "58P02"
    );
}

/// An invalid page size is 0A000 for an in-memory create too, not a panic (api.md §2.1): the
/// in-memory image is built at the page size, so `create_memory` checks it before building it.
#[test]
fn in_memory_create_rejects_invalid_page_size() {
    for (page_size, cause) in [
        (1000, "power of two"),
        (128, "too small"),
        (131072, "too large"),
    ] {
        let err = Database::create_memory(MemoryOptions {
            page_size,
            ..Default::default()
        })
        .err()
        .unwrap_or_else(|| panic!("page size {page_size} was accepted"));
        assert_eq!(err.code(), "0A000", "page size {page_size}");
        assert!(
            err.message.contains(cause),
            "page size {page_size}: {}",
            err.message
        );
    }
}

/// An empty path is 22023, never the in-memory backing (api.md §2.1).
#[test]
fn create_rejects_an_empty_path() {
    let err = Database::create("", CreateOptions::default())
        .err()
        .unwrap();
    assert_eq!(err.code(), "22023");
    assert_eq!(err.message, "database path must not be empty");
}

/// `open.read_only` contradicts creating a file: 22023, and nothing is created (api.md §2.1).
#[test]
fn create_rejects_read_only() {
    let path = tmp(&format!("create_read_only_{}.jed", std::process::id()));
    let _ = std::fs::remove_file(&path);
    let err = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                read_only: true,
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .err()
    .unwrap();
    assert_eq!(err.code(), "22023");
    assert_eq!(err.message, "a database cannot be created read-only");
    assert!(!path.exists(), "a refused create left a file");
    assert!(
        !PathBuf::from(format!("{}.lock", path.display())).exists(),
        "a refused create left a lock bundle"
    );
}

/// An invalid page size on a file create is 0A000 before anything is created (api.md §2.1).
#[test]
fn file_create_rejects_invalid_page_size_before_creating() {
    let path = tmp(&format!("create_bad_page_{}.jed", std::process::id()));
    let _ = std::fs::remove_file(&path);
    let err = Database::create(
        &path,
        CreateOptions {
            page_size: 1000,
            ..Default::default()
        },
    )
    .err()
    .unwrap();
    assert_eq!(err.code(), "0A000");
    assert!(!path.exists(), "a refused create left a file");
}

/// An in-memory database round-trips rows and honours its page size and storage limit.
#[test]
fn create_memory_round_trips() {
    let db = Database::create_memory(MemoryOptions {
        page_size: 1024,
        max_storage_bytes: 1 << 30,
        ..Default::default()
    })
    .unwrap();
    assert_eq!(db.page_size(), 1024);
    assert!(!db.read_only());
    db.execute("CREATE TABLE t (id i32 PRIMARY KEY, s text)", &[])
        .unwrap();
    db.execute("INSERT INTO t VALUES (1, 'a'), (2, 'b')", &[])
        .unwrap();
    let rows: Vec<_> = db
        .query("SELECT id, s FROM t ORDER BY id", &[])
        .unwrap()
        .collect::<Result<_, _>>()
        .unwrap();
    assert_eq!(
        rows,
        vec![
            vec![Value::Int(1), Value::Text("a".into())],
            vec![Value::Int(2), Value::Text("b".into())],
        ]
    );
    db.close().unwrap();
}

#[test]
fn create_with_custom_page_size_round_trips() {
    let path = tmp("page256.jed");
    let _ = std::fs::remove_file(&path);
    let db = Database::create(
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
    .session(SessionOptions::default());
    assert_eq!(db.page_size(), 256);
    drop(db);

    // The file's recorded page size survives reopen, and the on-disk u32 at offset 8 is 256.
    let bytes = std::fs::read(&path).unwrap();
    assert_eq!(u32::from_be_bytes(bytes[8..12].try_into().unwrap()), 256);
    let db = Database::open_with_options(
        &path,
        OpenOptions {
            skip_fsync: true,
            ..OpenOptions::default()
        },
    )
    .unwrap()
    .session(SessionOptions::default());
    assert_eq!(db.page_size(), 256);
}

#[test]
fn autocommit_persists_each_write_across_close() {
    // jed autocommits (spec/design/transactions.md §4.1): a write is durable as soon as it
    // succeeds, so it survives a `close` with no explicit `commit` — the opposite of the
    // original "no autocommit" model this test used to assert.
    let path = tmp("autocommit.jed");
    let _ = std::fs::remove_file(&path);
    let mut db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                skip_fsync: true,
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap()
    .session(SessionOptions::default());
    db.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY)", &[])
        .unwrap();
    db.query_outcome("INSERT INTO t VALUES (1)", &[]).unwrap(); // autocommitted, no explicit commit
    drop(db);

    let mut db = Database::open_with_options(
        &path,
        OpenOptions {
            skip_fsync: true,
            ..OpenOptions::default()
        },
    )
    .unwrap()
    .session(SessionOptions::default());
    match db.query_outcome("SELECT id FROM t", &[]).unwrap() {
        Outcome::Query { rows, .. } => {
            assert_eq!(
                rows,
                vec![vec![Value::Int(1)]],
                "autocommitted insert must persist"
            )
        }
        _ => panic!("expected a query"),
    }
}

#[test]
fn commit_and_rollback_are_noops_under_autocommit() {
    // With no explicit transaction open, both are lenient no-op successes (transactions.md §4.2).
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default());
    db.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY)", &[])
        .unwrap();
    db.query_outcome("INSERT INTO t VALUES (1)", &[]).unwrap();
    db.commit().unwrap();
    db.rollback().unwrap(); // does NOT undo the autocommitted insert
    match db.query("SELECT id FROM t", &[]).unwrap().next() {
        Some(row) => assert_eq!(row.unwrap(), vec![Value::Int(1)]),
        None => panic!("autocommitted row must remain"),
    }
}

#[test]
fn prepare_execute_and_query_with_params() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default());
    db.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY, v i32)", &[])
        .unwrap();
    let insert = db.prepare("INSERT INTO t VALUES ($1, $2)").unwrap();
    db.execute_prepared(&insert, &[Value::Int(1), Value::Int(100)])
        .unwrap();
    db.execute_prepared(&insert, &[Value::Int(2), Value::Int(200)])
        .unwrap();

    let select = db.prepare("SELECT id, v FROM t WHERE v = $1").unwrap();
    let mut rows = db.query_prepared(&select, &[Value::Int(200)]).unwrap();
    assert_eq!(rows.column_names(), &["id".to_string(), "v".to_string()]);
    let collected: Vec<Vec<Value>> = rows.by_ref().collect::<Result<_, _>>().unwrap();
    assert_eq!(collected, vec![vec![Value::Int(2), Value::Int(200)]]);
    assert!(rows.cost() >= 0);
}

#[test]
fn one_shot_query_iterates_rows() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default());
    db.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY)", &[])
        .unwrap();
    db.query_outcome("INSERT INTO t VALUES (1), (2), (3)", &[])
        .unwrap();
    let ids: Vec<Value> = db
        .query("SELECT id FROM t", &[])
        .unwrap()
        .map(|r| r.unwrap()[0].clone())
        .collect();
    assert_eq!(ids, vec![Value::Int(1), Value::Int(2), Value::Int(3)]);
}

#[test]
fn query_on_non_query_statement_is_total() {
    // `query` is the one total seam (spec/design/api.md §11): a non-query statement is observably a
    // `Rows` with no output columns, carrying its command tag — NOT a "use execute" error (the removed
    // effect-then-error surprise). A DDL run through `query` succeeds and yields an empty result.
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default());
    let mut rows = db
        .query("CREATE TABLE t (id i32 PRIMARY KEY)", &[])
        .unwrap();
    assert!(rows.column_names().is_empty());
    assert!(rows.next().is_none());
    assert_eq!(rows.rows_affected(), None); // DDL carries no row count
    // And a write run through `query` performs the write and exposes its tag.
    let mut ins = db.query("INSERT INTO t VALUES (1), (2)", &[]).unwrap();
    while ins.next().is_some() {}
    assert_eq!(ins.rows_affected(), Some(2));
}

#[test]
fn execute_returns_affected_row_count() {
    // The raw `execute` seam is exec-side sugar over the total `query` seam: it drains the cursor and
    // returns the command tag as an affected-row count (rusqlite's `execute -> usize`). A SELECT / DDL
    // carries no count and reports 0 (spec/design/api.md §11).
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default());
    assert_eq!(
        db.execute("CREATE TABLE t (id i32 PRIMARY KEY)", &[])
            .unwrap(),
        0 // DDL carries no row count
    );
    assert_eq!(
        db.execute("INSERT INTO t VALUES (1), (2), (3)", &[])
            .unwrap(),
        3
    );
    assert_eq!(
        db.execute("UPDATE t SET id = id + 10 WHERE id >= 2", &[])
            .unwrap(),
        2
    );
    assert_eq!(db.execute("DELETE FROM t WHERE id = 1", &[]).unwrap(), 1);
    assert_eq!(db.execute("SELECT id FROM t", &[]).unwrap(), 0); // a drained SELECT carries no count
    // The prepared exec sibling returns the same count off the total `query` seam.
    let ins = db.prepare("INSERT INTO t VALUES ($1)").unwrap();
    assert_eq!(db.execute_prepared(&ins, &[Value::Int(99)]).unwrap(), 1);
}

#[test]
fn errors_surface_with_sqlstate() {
    let db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default());
    assert_eq!(db.prepare("SELCT 1").err().unwrap().code(), "42601");
}

#[test]
fn commit_on_in_memory_is_noop_success() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default());
    db.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY)", &[])
        .unwrap();
    let before = db.txid();
    db.commit().unwrap(); // no open block -> a no-op success, not an error
    assert_eq!(db.txid(), before, "a no-op commit advances nothing");
    assert!(db.path().is_none());
}

#[test]
fn incremental_commit_round_trips_to_canonical_image() {
    // A commit is now an *incremental* dirty-page write (P6.1 part B), so the on-disk file is no
    // longer byte-identical to a from-scratch `to_image` (it carries leaked pages and only the
    // alternate meta slot is bumped). The contract instead: reopening the incrementally-written
    // file yields the identical *logical* tree — its canonical re-serialization matches the live
    // db's, byte-for-byte (spec/fileformat/format.md, *Allocation & incremental commit*).
    let path = tmp("incremental_canonical.jed");
    let _ = std::fs::remove_file(&path);
    let mut db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                skip_fsync: true,
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap()
    .session(SessionOptions::default());
    db.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY, v i32)", &[])
        .unwrap();
    db.query_outcome("INSERT INTO t VALUES (5, 50)", &[])
        .unwrap();
    db.commit().unwrap();
    let canonical = db.to_image(db.page_size(), db.txid()).unwrap();
    drop(db);

    let reopened = Database::open_with_options(
        &path,
        OpenOptions {
            skip_fsync: true,
            ..OpenOptions::default()
        },
    )
    .unwrap()
    .session(SessionOptions::default());
    assert_eq!(
        reopened
            .to_image(reopened.page_size(), reopened.txid())
            .unwrap(),
        canonical,
        "the incremental file must decode to the identical canonical image"
    );
}

#[test]
fn open_read_only_blocks_writes_and_never_touches_the_file() {
    // Read-only open (api.md §2.1): the handle behaves like PostgreSQL hot standby — every
    // transaction defaults to READ ONLY, an explicit READ WRITE request and any write are
    // 25006, and the file bytes are never touched.
    let path = tmp("readonly.jed");
    let _ = std::fs::remove_file(&path);
    let mut db = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                skip_fsync: true,
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap()
    .session(SessionOptions::default());
    db.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY)", &[])
        .unwrap();
    db.query_outcome("INSERT INTO t VALUES (1)", &[]).unwrap();
    drop(db);
    let before = std::fs::read(&path).unwrap();

    let mut db = Database::open_with_options(
        &path,
        OpenOptions {
            read_only: true,
            skip_fsync: true,
            ..OpenOptions::default()
        },
    )
    .unwrap()
    .session(SessionOptions::default());
    assert!(db.read_only());

    // Reads work — bare and inside an explicit block (plain BEGIN defaults to READ ONLY here).
    match db.query_outcome("SELECT id FROM t", &[]).unwrap() {
        Outcome::Query { rows, .. } => assert_eq!(rows, vec![vec![Value::Int(1)]]),
        _ => panic!("expected a query"),
    }
    db.query_outcome("BEGIN", &[]).unwrap();
    db.query_outcome("SELECT id FROM t", &[]).unwrap();
    db.query_outcome("COMMIT", &[]).unwrap();

    // Autocommit writes are 25006 (the implicit transaction is read-only)...
    assert_eq!(
        db.query_outcome("INSERT INTO t VALUES (2)", &[])
            .unwrap_err()
            .code(),
        "25006"
    );
    // ...as are writes inside a block (which then poisons, like any in-block error)...
    db.query_outcome("BEGIN", &[]).unwrap();
    assert_eq!(
        db.query_outcome("DELETE FROM t", &[]).unwrap_err().code(),
        "25006"
    );
    assert_eq!(
        db.query_outcome("SELECT id FROM t", &[])
            .unwrap_err()
            .code(),
        "25P02"
    );
    db.query_outcome("ROLLBACK", &[]).unwrap();
    // ...and an explicit READ WRITE request, via SQL or the host API.
    assert_eq!(
        db.query_outcome("BEGIN READ WRITE", &[])
            .unwrap_err()
            .code(),
        "25006"
    );
    assert_eq!(db.begin(true).err().unwrap().code(), "25006");
    db.view(|tx| tx.query("SELECT id FROM t", &[]).map(|_| ()))
        .unwrap();
    assert_eq!(
        db.update(|tx| tx.query_outcome("DELETE FROM t", &[]).map(|_| ()))
            .err()
            .unwrap()
            .code(),
        "25006"
    );
    drop(db);

    // The file is byte-identical after the whole read-only session.
    assert_eq!(std::fs::read(&path).unwrap(), before);

    // A normal reopen is writable again.
    let mut db = Database::open_with_options(
        &path,
        OpenOptions {
            skip_fsync: true,
            ..OpenOptions::default()
        },
    )
    .unwrap()
    .session(SessionOptions::default());
    assert!(!db.read_only());
    db.query_outcome("INSERT INTO t VALUES (2)", &[]).unwrap();
}

#[test]
fn rows_affected_reports_dml_counts() {
    // The affected-row count (api.md §4): INSERT/UPDATE/DELETE without RETURNING report
    // how many rows they touched (PostgreSQL's command-tag count); a DML statement that
    // matched nothing reports Some(0); DDL and transaction control report None; DML with
    // RETURNING is a query outcome (its row count is the result's length).
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default());
    let affected = |out: Outcome| match out {
        Outcome::Statement { rows_affected, .. } => rows_affected,
        Outcome::Query { .. } => panic!("expected a statement outcome"),
    };

    let ddl = db
        .query_outcome("CREATE TABLE t (id i32 PRIMARY KEY, v i32)", &[])
        .unwrap();
    assert_eq!(affected(ddl), None);
    let ins = db
        .query_outcome("INSERT INTO t VALUES (1, 10), (2, 20), (3, 30)", &[])
        .unwrap();
    assert_eq!(affected(ins), Some(3));
    let upd = db
        .query_outcome("UPDATE t SET v = v + 1 WHERE id <= 2", &[])
        .unwrap();
    assert_eq!(affected(upd), Some(2));
    let del = db.query_outcome("DELETE FROM t WHERE id = 3", &[]).unwrap();
    assert_eq!(affected(del), Some(1));
    let none = db
        .query_outcome("DELETE FROM t WHERE id = 99", &[])
        .unwrap();
    assert_eq!(affected(none), Some(0));
    let begin = db.query_outcome("BEGIN", &[]).unwrap();
    assert_eq!(affected(begin), None);
    let commit = db.query_outcome("COMMIT", &[]).unwrap();
    assert_eq!(affected(commit), None);

    // INSERT ... SELECT counts the inserted rows; DML with RETURNING is a Query.
    db.query_outcome("CREATE TABLE dst (id i32 PRIMARY KEY)", &[])
        .unwrap();
    let ins_sel = db
        .query_outcome("INSERT INTO dst SELECT id FROM t", &[])
        .unwrap();
    assert_eq!(affected(ins_sel), Some(2));
    match db
        .query_outcome("DELETE FROM dst RETURNING id", &[])
        .unwrap()
    {
        Outcome::Query { rows, .. } => assert_eq!(rows.len(), 2),
        _ => panic!("RETURNING must yield a query outcome"),
    }
}
