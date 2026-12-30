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
    .session(SessionOptions::default())
    .unwrap();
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
    .session(SessionOptions::default())
    .unwrap();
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
    .session(SessionOptions::default())
    .unwrap();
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
            err.message().contains(cause),
            "page size {page_size}: {}",
            err.message()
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
    assert_eq!(err.message(), "database path must not be empty");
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
    assert_eq!(err.message(), "a database cannot be created read-only");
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
        max_storage_bytes: crate::Limit::At(1 << 30),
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
    .session(SessionOptions::default())
    .unwrap();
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
    .session(SessionOptions::default())
    .unwrap();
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
    .session(SessionOptions::default())
    .unwrap();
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
    .session(SessionOptions::default())
    .unwrap();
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
        .session(SessionOptions::default())
        .unwrap();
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
        .session(SessionOptions::default())
        .unwrap();
    db.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY, v i32)", &[])
        .unwrap();
    let insert = db.prepare("INSERT INTO t VALUES ($1, $2)").unwrap();
    db.execute(&insert, &[Value::Int(1), Value::Int(100)])
        .unwrap();
    db.execute(&insert, &[Value::Int(2), Value::Int(200)])
        .unwrap();

    let select = db.prepare("SELECT id, v FROM t WHERE v = $1").unwrap();
    let mut rows = db.query(&select, &[Value::Int(200)]).unwrap();
    assert_eq!(rows.column_names(), &["id".to_string(), "v".to_string()]);
    let collected: Vec<Vec<Value>> = rows
        .by_ref()
        .map(|r| r.map(jed::Row::into_values))
        .collect::<Result<_, _>>()
        .unwrap();
    assert_eq!(collected, vec![vec![Value::Int(2), Value::Int(200)]]);
    assert!(rows.cost() >= 0);
}

#[test]
fn one_shot_query_iterates_rows() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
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
        .session(SessionOptions::default())
        .unwrap();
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
        .session(SessionOptions::default())
        .unwrap();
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
    assert_eq!(db.execute(&ins, &[Value::Int(99)]).unwrap(), 1);
}

#[test]
fn errors_surface_with_sqlstate() {
    let db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
    assert_eq!(db.prepare("SELCT 1").err().unwrap().code(), "42601");
}

#[test]
fn commit_on_in_memory_is_noop_success() {
    let mut db = Database::create_memory(MemoryOptions::default())
        .unwrap()
        .session(SessionOptions::default())
        .unwrap();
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
    .session(SessionOptions::default())
    .unwrap();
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
    .session(SessionOptions::default())
    .unwrap();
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
    .session(SessionOptions::default())
    .unwrap();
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
    .session(SessionOptions::default())
    .unwrap();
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
    assert_eq!(
        db.execute("BEGIN READ WRITE", &[])
            .map(|_| ())
            .err()
            .unwrap()
            .code(),
        "25006"
    );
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
    .session(SessionOptions::default())
    .unwrap();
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
        .session(SessionOptions::default())
        .unwrap();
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

#[test]
fn execution_stats() {
    let db = Database::create_memory(MemoryOptions::default()).unwrap();
    let mut s = db
        .session(SessionOptions {
            capture_plan: true,
            max_cost: crate::Limit::At(100000),
            lifetime_max_cost: crate::Limit::At(1000000),
            ..Default::default()
        })
        .unwrap();
    let mut plain = db
        .session(SessionOptions {
            max_cost: crate::Limit::At(100000),
            ..Default::default()
        })
        .unwrap();
    s.execute("CREATE TABLE t (id i32 PRIMARY KEY, v i32)", &[])
        .unwrap();
    s.execute("INSERT INTO t VALUES (1,10),(2,20),(3,30)", &[])
        .unwrap();
    for sql in [
        "SELECT 1 LIMIT 1",
        "SELECT id FROM t",
        "SELECT count(*),sum(v) FROM t",
        "SELECT count(*),sum(v) FROM t WHERE v>0",
        "SELECT v FROM t WHERE v>0 LIMIT 2",
        "SELECT x FROM (SELECT v+1 AS x FROM t WHERE v>0 LIMIT 4) d WHERE x>0 LIMIT 2",
        "SELECT id FROM t ORDER BY v LIMIT 2",
        "WITH a AS (SELECT id FROM t) SELECT id FROM a",
        "SELECT id FROM t UNION ALL SELECT id FROM t",
    ] {
        let stmt = s.prepare(sql).unwrap();
        for _ in 0..2 {
            let before = s.lifetime_cost();
            let mut rows = s.query(&stmt, &[]).unwrap();
            assert!(!rows.stats().complete);
            assert_eq!(rows.stats().actual_rows, 0);
            for op in rows.stats().plan {
                assert_eq!(
                    [
                        op.actual_rows,
                        op.input_rows,
                        op.rows_removed,
                        op.loops,
                        op.hash_build_rows,
                        op.hash_probe_rows
                    ],
                    [None; 6]
                );
            }
            let result = rows.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
            rows.close();
            let stats = rows.stats();
            assert!(stats.complete);
            assert_eq!(stats.actual_rows, result.len() as i64);
            assert_eq!(stats.actual_cost, s.lifetime_cost() - before);
            assert!(stats.plan[0].estimated_cost > 0);
            assert_eq!(stats.plan[0].actual_cost, stats.actual_cost);
            assert_eq!(stats.plan[0].actual_rows, Some(stats.actual_rows as u64));
            if sql == "SELECT 1 LIMIT 1" {
                assert_eq!(stats.plan[0].input_rows, Some(1));
                assert_eq!(stats.plan[1].node, "Result");
                assert_eq!(stats.plan[1].actual_rows, Some(1));
            }
            let profile = plain
                .query(&format!("EXPLAIN ANALYZE {sql}"), &[])
                .unwrap()
                .collect::<jed::Result<Vec<_>>>()
                .unwrap();
            assert_eq!(profile.len(), stats.plan.len() + 1);
            let verbose = plain
                .query(&format!("EXPLAIN (ANALYZE, VERBOSE) {sql}"), &[])
                .unwrap()
                .collect::<jed::Result<Vec<_>>>()
                .unwrap();
            assert_eq!(verbose.len(), profile.len());
            for (row, op) in verbose.iter().skip(1).zip(stats.plan) {
                assert_eq!(
                    row[6..],
                    [
                        op.actual_rows,
                        op.input_rows,
                        op.rows_removed,
                        op.loops,
                        op.hash_build_rows,
                        op.hash_probe_rows
                    ]
                    .map(|n| Value::Int(n.map_or(-1, |n| n as i64))),
                    "{sql}: {}",
                    op.node
                );
            }
            for (row, op) in profile.iter().skip(1).zip(stats.plan) {
                assert_eq!(row[1], Value::Text(op.node.clone()));
                assert_eq!(row[5], Value::Int(op.actual_cost));
            }
            let mut other = plain.query(&stmt, &[]).unwrap();
            assert_eq!(
                other.by_ref().collect::<jed::Result<Vec<_>>>().unwrap(),
                result
            );
            assert_eq!(other.cost(), stats.actual_cost);
            assert!(other.stats().plan.is_empty());
        }
    }
    let sql = "SELECT id FROM t WHERE id = $1";
    let point = s.prepare(sql).unwrap();
    for value in [Value::Int(1), Value::Null, Value::Int(3), Value::Int(1)] {
        let args = [value];
        let mut read = s.query(&point, &args).unwrap();
        read.close();
        let stats = read.stats();
        let explain = plain
            .query(&format!("EXPLAIN {sql}"), &args)
            .unwrap()
            .collect::<jed::Result<Vec<_>>>()
            .unwrap();
        assert_eq!(stats.plan.len(), explain.len());
        for (node, row) in stats.plan.iter().zip(explain) {
            assert_eq!(
                row,
                vec![
                    Value::Int(node.depth),
                    Value::Text(node.node.clone()),
                    Value::Text(node.detail.clone()),
                    Value::Int(node.estimated_rows),
                    Value::Int(node.estimated_cost)
                ]
            );
        }
    }
    let mut early = s.query("SELECT id FROM t", &[]).unwrap();
    early.next().unwrap().unwrap();
    early.close();
    assert!(early.next().is_none());
    assert!(!early.stats().complete);
    assert_eq!(early.stats().actual_rows, 1);
    assert!(early.stats().plan.iter().all(|op| op.actual_rows.is_none()));
    s.set_max_cost(crate::Limit::At(1)).unwrap();
    let mut failed = s.query("SELECT sum(v) FROM t", &[]).unwrap();
    assert_eq!(failed.next().unwrap().unwrap_err().code(), "54P01");
    assert!(!failed.stats().complete);
    assert_eq!(failed.stats().actual_rows, 0);
}

#[test]
fn execution_paths() {
    let db = Database::create_memory(MemoryOptions::default()).unwrap();
    let limits = SessionOptions {
        max_cost: crate::Limit::At(100_000),
        lifetime_max_cost: crate::Limit::At(1_000_000),
        max_query_memory_bytes: crate::Limit::At(1 << 20),
        ..Default::default()
    };
    let mut plain = db.session(limits.clone()).unwrap();
    plain
        .execute("CREATE TABLE t(id i32 PRIMARY KEY, v i32)", &[])
        .unwrap();
    plain
        .execute("INSERT INTO t VALUES (1,10),(2,20),(3,30)", &[])
        .unwrap();
    let mut traced = db
        .session(SessionOptions {
            capture_paths: true,
            ..limits.clone()
        })
        .unwrap();
    let mut both = db
        .session(SessionOptions {
            capture_paths: true,
            capture_plan: true,
            ..limits
        })
        .unwrap();
    let point = traced.prepare("SELECT v FROM t WHERE id=$1").unwrap();
    for key in [1, 5, 3] {
        let args = [Value::Int(key)];
        let mut a = plain.query(&point, &args).unwrap();
        let mut b = traced.query(&point, &args).unwrap();
        let mut c = both.query(&point, &args).unwrap();
        assert!(b.stats().paths.is_empty());
        let expected = a.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
        assert_eq!(
            b.by_ref().collect::<jed::Result<Vec<_>>>().unwrap(),
            expected
        );
        assert_eq!(
            c.by_ref().collect::<jed::Result<Vec<_>>>().unwrap(),
            expected
        );
        assert!(a.stats().paths.is_empty());
        assert!(b.stats().plan.is_empty());
        assert!(!c.stats().plan.is_empty());
        assert_eq!(a.cost(), b.cost());
        assert_eq!(a.cost(), c.cost());
        b.close();
        assert_eq!(b.stats().paths, c.stats().paths);
        let hit = b
            .stats()
            .paths
            .iter()
            .find(|p| p.path == "scan/point")
            .unwrap();
        assert_eq!(hit.calls, 1);
        assert_eq!(hit.rows, Some(expected.len() as u64));
        let columnar = b.stats().paths.iter().any(|p| p.path == "project/column");
        assert_eq!(
            hit.materialized_rows,
            if columnar { Some(0) } else { hit.rows }
        );
        assert_eq!(hit.decoded_bytes, None);
    }
    let mut first = traced.query("SELECT id FROM t LIMIT 2", &[]).unwrap();
    first.next().unwrap().unwrap();
    assert!(first.stats().paths.is_empty());
    let mut other = traced.query("SELECT id FROM t LIMIT 1", &[]).unwrap();
    other.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
    first.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
    assert_eq!(other.stats().paths[0].rows, Some(1));
    assert_eq!(first.stats().paths[0].rows, Some(2));
    let mut early = traced.query("SELECT id FROM t ORDER BY v", &[]).unwrap();
    early.next().unwrap().unwrap();
    early.close();
    assert!(early.stats().paths.is_empty());
    traced.set_max_cost(crate::Limit::At(1)).unwrap();
    let mut failed = traced.query("SELECT sum(v) FROM t", &[]).unwrap();
    assert_eq!(failed.next().unwrap().unwrap_err().code(), "54P01");
    assert!(failed.stats().paths.is_empty());
}

#[test]
fn execution_paths_index_integer_fold() {
    let path = tmp("paths-index-fold.jed");
    let _ = std::fs::remove_file(&path);
    {
        let db = Database::create(&path, CreateOptions::default()).unwrap();
        let mut s = db.session(SessionOptions::default()).unwrap();
        for sql in [
            "CREATE TABLE t(id bigint PRIMARY KEY, k bigint, a bigint, b bigint)",
            "INSERT INTO t SELECT g, g%64, -g, -g FROM generate_series(1,2048) AS g",
            "CREATE INDEX by_k ON t(k, a DESC NULLS FIRST)",
            "ANALYZE t",
        ] {
            s.execute(sql, &[]).unwrap();
        }
    }
    let db = Database::open(&path).unwrap();
    let mut s = db
        .session(SessionOptions {
            capture_paths: true,
            capture_plan: true,
            max_cost: crate::Limit::At(1_000_000),
            lifetime_max_cost: crate::Limit::At(10_000_000),
            ..Default::default()
        })
        .unwrap();
    // The writer sees both the page's original keys and a private replacement.
    s.execute("BEGIN", &[]).unwrap();
    s.execute("UPDATE t SET a=NULL, b=NULL WHERE id=1", &[])
        .unwrap();
    let mut costs = Vec::new();
    for (col, name) in [("a", "scan/covering"), ("b", "scan/index")] {
        let sql = format!(
            "SELECT count(*), count({col}), min({col}), max({col}), sum({col}), sum({col}) \
             FROM t WHERE k=$1"
        );
        let mut rows = s.query(&sql, &[Value::Int(1)]).unwrap();
        let values = rows.next().unwrap().unwrap();
        assert_eq!(values[1], Value::Int(31));
        assert_eq!(values[4], values[5]);
        assert!(rows.next().is_none());
        let stats = rows.stats();
        let path = stats.paths.iter().find(|p| p.path == name).expect(&sql);
        assert_eq!((path.rows, path.materialized_rows), (Some(32), Some(0)));
        assert_eq!(stats.plan[0].actual_cost, stats.actual_cost);
        costs.push((stats.actual_cost, stats.plan[0].estimated_cost));
    }
    assert!(costs[0].0 < costs[1].0);
    assert_eq!(costs[1].0 - costs[0].0, costs[1].1 - costs[0].1);
    for (sql, visited) in [
        ("SELECT min(a) FROM t WHERE k=1", 1),
        ("SELECT id FROM t WHERE k=1 LIMIT 3", 3),
        ("SELECT id FROM t ORDER BY k, a DESC NULLS FIRST LIMIT 3", 3),
    ] {
        let mut rows = s.query(sql, &[]).unwrap();
        let values = rows.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
        assert_eq!(values.len(), visited);
        let stats = rows.stats();
        let path = stats
            .paths
            .iter()
            .find(|p| p.path == "scan/covering")
            .expect(sql);
        assert_eq!(
            (path.rows, path.materialized_rows),
            (Some(visited as u64), Some(visited as u64))
        );
        assert_eq!(stats.plan[0].actual_cost, stats.actual_cost);
    }
    s.execute("ROLLBACK", &[]).unwrap();
}

#[test]
fn execution_paths_gin_integer_cover() {
    let db = Database::create_memory(MemoryOptions::default()).unwrap();
    let mut s = db
        .session(SessionOptions {
            capture_paths: true,
            capture_plan: true,
            max_cost: crate::Limit::At(1_000_000),
            lifetime_max_cost: crate::Limit::At(10_000_000),
            ..Default::default()
        })
        .unwrap();
    s.execute(
        "CREATE TABLE docs(id bigint PRIMARY KEY, tags integer[])",
        &[],
    )
    .unwrap();
    s.execute(
        "INSERT INTO docs SELECT g, ARRAY[g, g+1] FROM generate_series(1,256) g",
        &[],
    )
    .unwrap();
    s.execute("CREATE INDEX docs_gin ON docs USING gin(tags)", &[])
        .unwrap();
    for (sql, args, visited) in [
        (
            "SELECT id FROM docs WHERE tags @> ARRAY[$1::integer, $2::integer] ORDER BY id",
            vec![Value::Int(7), Value::Int(8)],
            1,
        ),
        (
            "SELECT id FROM docs WHERE tags && ARRAY[4,7] ORDER BY id DESC LIMIT 2 OFFSET 1",
            vec![],
            3,
        ),
        (
            "SELECT id FROM docs WHERE 7 = ANY(tags) ORDER BY id",
            vec![],
            2,
        ),
    ] {
        let mut rows = s.query(sql, &args).unwrap();
        for row in rows.by_ref() {
            row.unwrap();
        }
        let stats = rows.stats();
        assert_eq!(stats.plan[0].actual_cost, stats.actual_cost);
        let path = stats
            .paths
            .iter()
            .find(|p| p.path == "scan/covering")
            .expect(sql);
        assert_eq!(
            (path.rows, path.materialized_rows),
            (Some(visited), Some(0))
        );
    }
    for sql in [
        "SELECT id FROM docs WHERE tags @> ARRAY[7] AND id <> 7",
        "SELECT id FROM docs WHERE tags @> '{}'::integer[]",
        "SELECT id FROM docs WHERE tags = ARRAY[7,8]",
    ] {
        let mut rows = s.query(sql, &[]).unwrap();
        for row in rows.by_ref() {
            row.unwrap();
        }
        assert!(
            rows.stats().paths.iter().all(|p| p.path != "scan/covering"),
            "{sql}"
        );
    }
}

#[test]
fn execution_paths_array_reductions() {
    let path = tmp("paths-arrays.jed");
    let _ = std::fs::remove_file(&path);
    {
        let db = Database::create(&path, CreateOptions::default()).unwrap();
        let mut s = db.session(SessionOptions::default()).unwrap();
        s.execute("CREATE TABLE t(id i32 PRIMARY KEY, tags bigint[])", &[])
            .unwrap();
        s.execute("INSERT INTO t VALUES (1,NULL),(2,'{}')", &[])
            .unwrap();
        s.execute(
            "INSERT INTO t SELECT g, ARRAY[0::bigint, g::bigint] FROM generate_series(3, 1024) g",
            &[],
        )
        .unwrap();
    }
    let db = Database::open(&path).unwrap();
    let mut s = db
        .session(SessionOptions {
            capture_paths: true,
            capture_plan: true,
            max_cost: crate::Limit::At(100_000),
            lifetime_max_cost: crate::Limit::At(1_000_000),
            ..Default::default()
        })
        .unwrap();
    for (sql, args, path) in [
        (
            "SELECT count(*), count(cardinality(tags)), sum(cardinality(tags)), \
             min(cardinality(tags)), max(cardinality(tags)) FROM t",
            vec![],
            "aggregate/packed",
        ),
        (
            "SELECT count(*) FROM t WHERE tags @> ARRAY[$1::bigint]",
            vec![Value::Int(0)],
            "aggregate/column",
        ),
        (
            "SELECT sum(cardinality(tags)) FROM t WHERE tags && ARRAY[$1::bigint]",
            vec![Value::Int(3)],
            "aggregate/column",
        ),
    ] {
        let mut rows = s.query(sql, &args).unwrap();
        let actual = rows.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
        let stats = rows.stats();
        assert_eq!(stats.plan[0].actual_cost, stats.actual_cost);
        let fold = stats.paths.iter().find(|p| p.path == path).unwrap();
        assert_eq!(fold.rows, Some(1024));
        jed::tooling::LANE_CEILING_OFF.set(true);
        let mut ordinary = s.query(sql, &args).unwrap();
        let want = ordinary.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
        jed::tooling::LANE_CEILING_OFF.set(false);
        assert_eq!(actual, want, "{sql}");
        assert_eq!(rows.cost(), ordinary.cost(), "{sql}");
    }
}

#[test]
fn execution_paths_projected_exact_integers() {
    let path = tmp("paths-projected-exact.jed");
    let _ = std::fs::remove_file(&path);
    {
        let db = Database::create(&path, CreateOptions::default()).unwrap();
        let mut s = db.session(SessionOptions::default()).unwrap();
        s.execute("CREATE TABLE t(id i32 PRIMARY KEY, k i32, v i64)", &[])
            .unwrap();
        s.execute(
            "INSERT INTO t SELECT g,g%17,CASE WHEN g%7=0 OR g%17=11 THEN NULL \
             ELSE (g-350)::i64*1000000000000 END FROM generate_series(1,700) AS g",
            &[],
        )
        .unwrap();
    }
    let db = Database::open(&path).unwrap();
    let mut s = db
        .session(SessionOptions {
            capture_paths: true,
            capture_plan: true,
            max_cost: crate::Limit::At(100_000),
            lifetime_max_cost: crate::Limit::At(1_000_000),
            max_query_memory_bytes: crate::Limit::At(1 << 20),
            ..Default::default()
        })
        .unwrap();
    for (sql, path) in [
        (
            "SELECT k,sum(v)::i64,avg(v),min(v),count(v),count(*) FROM \
             (SELECT k,v FROM t WHERE k>3) d GROUP BY k ORDER BY 1",
            "group/typed",
        ),
        (
            "WITH c AS MATERIALIZED (SELECT v AS x,k AS g FROM t) \
             SELECT k,sum(v+v),avg(v),max(v),count(v),count(*) FROM \
             (SELECT g AS k,x AS v FROM c WHERE g>3) d GROUP BY k ORDER BY 1",
            "group/typed",
        ),
        (
            "WITH c AS MATERIALIZED (SELECT v AS x,k AS g FROM t) \
             SELECT sum(v),avg(v),count(v),count(*) FROM \
             (SELECT g AS k,x AS v FROM c WHERE g>3) d",
            "aggregate/typed",
        ),
        (
            "WITH c AS MATERIALIZED (SELECT v,k FROM t) \
             SELECT sum(v),avg(v),count(*) FROM c WHERE k>18",
            "aggregate/typed",
        ),
    ] {
        // Compare the native profile with a forced handover / reader spill.
        s.set_work_mem(crate::Limit::At(1 << 20)).unwrap();
        let mut typed = s.query(sql, &[]).unwrap();
        let actual = typed.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
        let stats = typed.stats();
        assert!(
            stats
                .paths
                .iter()
                .any(|p| p.path == path && p.rows == Some(700) && p.materialized_rows == Some(0)),
            "{sql}: {:?}",
            stats.paths
        );
        s.set_work_mem(crate::Limit::At(1024)).unwrap();
        let mut spilled = s.query(sql, &[]).unwrap();
        let expected = spilled.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
        assert_eq!(actual, expected, "{sql}");
        assert_eq!(stats.plan, spilled.stats().plan, "{sql}");
        assert_eq!(stats.actual_cost, spilled.stats().actual_cost, "{sql}");
    }
    // The predicate and duplicate aliases all read the same source lane.
    // Neither projecting an unused column nor scanning a sealed block should
    // decode it again.
    s.set_work_mem(crate::Limit::At(1 << 20)).unwrap();
    for sql in [
        "SELECT a%4,count(*),sum(b+b),min(b) FROM \
         (SELECT k AS a,k AS b,v FROM t WHERE k>3) d GROUP BY 1",
        "SELECT sum(v),avg(x),max(v),count(*) FROM \
         (SELECT v AS x,v FROM t WHERE v>0 ORDER BY id DESC LIMIT 700) d",
        "WITH p AS MATERIALIZED (SELECT k AS g,k AS h FROM t WHERE k>=0) \
         SELECT g,count(*),sum(h),max(g) FROM p GROUP BY g",
    ] {
        let mut rows = s.query(sql, &[]).unwrap();
        for row in &mut rows {
            row.unwrap();
        }
        let stats = rows.stats();
        assert_eq!(stats.plan[0].actual_cost, stats.actual_cost);
        assert!(
            stats
                .paths
                .iter()
                .any(|p| p.path == "decode/integer" && p.rows == Some(700)),
            "{sql}: {:?}",
            stats.paths
        );
    }
    // Two references share the producer's duplicate nullable output but
    // apply independent selections, including across an incomplete block.
    let sql = "WITH p AS MATERIALIZED (SELECT v AS x,k,v AS y FROM t WHERE k>=0 ORDER BY id DESC) \
               SELECT (SELECT sum(x) FROM p WHERE k=0),(SELECT sum(y) FROM p WHERE k=11)";
    let mut typed = s.query(sql, &[]).unwrap();
    let actual = typed.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
    let stats = typed.stats();
    for (path, rows) in [("decode/integer", 1400), ("aggregate/typed", 1400)] {
        assert!(
            stats
                .paths
                .iter()
                .any(|p| p.path == path && p.rows == Some(rows)),
            "{sql}: {:?}",
            stats.paths
        );
    }
    s.set_work_mem(crate::Limit::At(1024)).unwrap();
    let mut spilled = s.query(sql, &[]).unwrap();
    let expected = spilled.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
    assert_eq!(actual, expected);
    assert_eq!(stats.plan, spilled.stats().plan);
}

#[test]
fn execution_paths_buffered_integer_groups() {
    let path = tmp("paths-buffered-groups.jed");
    let _ = std::fs::remove_file(&path);
    {
        let db = Database::create(&path, CreateOptions::default()).unwrap();
        let mut s = db.session(SessionOptions::default()).unwrap();
        s.execute("CREATE TABLE t(id i32 PRIMARY KEY, p i32, q i32)", &[])
            .unwrap();
        s.execute(
            "INSERT INTO t SELECT g,CASE WHEN g%19=0 THEN NULL ELSE g-300 END,g%11 \
             FROM generate_series(1, 700) AS g",
            &[],
        )
        .unwrap();
    }
    let db = Database::open(&path).unwrap();
    let mut s = db
        .session(SessionOptions {
            capture_paths: true,
            capture_plan: true,
            max_cost: crate::Limit::At(100_000),
            lifetime_max_cost: crate::Limit::At(1_000_000),
            max_query_memory_bytes: crate::Limit::At(1 << 20),
            ..Default::default()
        })
        .unwrap();
    for sql in [
        "WITH c AS MATERIALIZED (SELECT p,q FROM t) \
         SELECT p/7,count(*),count(q),sum(q),min(q),max(q) FROM c GROUP BY p/7 \
         HAVING sum(q)>0 ORDER BY sum(q)+count(*) DESC,1 LIMIT 10",
        "WITH c AS MATERIALIZED (SELECT id,p*q AS v FROM t ORDER BY id DESC LIMIT 600 OFFSET 37) \
         SELECT (id%17)*4096,count(*),sum(v+id),min(v),max(v) FROM c WHERE v>0 GROUP BY 1 ORDER BY 1",
        "WITH c AS MATERIALIZED (SELECT id,p,q FROM t) \
         SELECT (k%17)*4096,count(v),sum(v) FROM (SELECT id AS k,p*q AS v FROM c) d \
         GROUP BY 1 ORDER BY 1",
        "WITH c AS MATERIALIZED (SELECT p,q FROM t) \
         SELECT p::text,count(*),count(q),sum(q),min(q),max(q) FROM c GROUP BY 1 ORDER BY 1 LIMIT 10",
        "WITH c AS MATERIALIZED (SELECT id,p,q FROM t ORDER BY id DESC LIMIT 600 OFFSET 20) \
         SELECT lower('TAG'||(p/3%19)::text||'東京'),q,count(*),sum(id) FROM c WHERE q>1 \
         GROUP BY 1,2 ORDER BY 1,2 LIMIT 10",
    ] {
        s.set_work_mem(crate::Limit::At(1 << 20)).unwrap();
        let mut typed = s.query(sql, &[]).unwrap();
        let actual = typed.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
        let stats = typed.stats();
        assert_eq!(stats.plan[0].actual_cost, stats.actual_cost);
        assert!(
            stats
                .paths
                .iter()
                .any(|p| p.path == "group/typed" && p.materialized_rows == Some(0)),
            "{sql}: {:?}",
            stats.paths
        );
        // Force the ordinary blocking-spill implementation of the same
        // logical plan, including its complete per-node profile.
        s.set_work_mem(crate::Limit::At(1024)).unwrap();
        let mut spilled = s.query(sql, &[]).unwrap();
        let expected = spilled.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
        assert!(spilled.stats().paths.iter().any(|p| p.path == "group/row"));
        assert_eq!(actual, expected, "{sql}");
        assert_eq!(stats.plan, spilled.stats().plan, "{sql}");
    }

    // The eleven distinct keys fit in both budgets. The decorated
    // reader, however, must reserve the text of all 700 inputs.
    let sql = "WITH c AS MATERIALIZED (SELECT q FROM t) \
               SELECT q::text,count(*) FROM c GROUP BY 1 ORDER BY 1";
    let width = crate::costs::MEMORY_ROW + 2 * crate::costs::MEMORY_VALUE;
    let fixed = 700 * width as usize;
    for (extra, expected) in [(100, "group/row"), (1400, "group/typed")] {
        s.set_work_mem(crate::Limit::effective((fixed + extra) as u64))
            .unwrap();
        let mut q = s.query(sql, &[]).unwrap();
        assert_eq!(
            q.by_ref().collect::<jed::Result<Vec<_>>>().unwrap().len(),
            11
        );
        let stats = q.stats();
        assert!(
            stats.paths.iter().any(|p| p.path == expected),
            "{extra}: {:?}",
            stats.paths
        );
    }
}

#[test]
fn execution_paths_byte_groups() {
    let path = tmp("paths-byte-groups.jed");
    let _ = std::fs::remove_file(&path);
    {
        let db = Database::create(&path, CreateOptions::default()).unwrap();
        let mut s = db.session(SessionOptions::default()).unwrap();
        s.execute(
            "CREATE TABLE t(id i32 PRIMARY KEY, a uuid, b bytea, n i32)",
            &[],
        )
        .unwrap();
        s.execute(
            "INSERT INTO t SELECT g, CASE WHEN g%11=0 THEN NULL ELSE md5((g%37)::text)::uuid END, \
             CASE WHEN g%13=0 THEN NULL WHEN g%2=0 THEN (g%37)::text::bytea ELSE \
             decode(md5((g%37)::text),'hex') END, g%5 FROM generate_series(1,700) AS g",
            &[],
        )
        .unwrap();
    }
    let db = Database::open(&path).unwrap();
    let mut s = db
        .session(SessionOptions {
            capture_paths: true,
            capture_plan: true,
            max_cost: crate::Limit::At(100_000),
            lifetime_max_cost: crate::Limit::At(1_000_000),
            max_query_memory_bytes: crate::Limit::At(1 << 20),
            ..Default::default()
        })
        .unwrap();
    {
        let mut q = s
            .query(
                "SELECT sum(octet_length(b)),sum(bit_length(b)),count(b) FROM t",
                &[],
            )
            .unwrap();
        q.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
        let stats = q.stats();
        assert!(
            stats.paths.iter().any(|p| p.path == "aggregate/column"
                && p.rows == Some(700)
                && p.materialized_rows == Some(0)),
            "{:?}",
            stats.paths
        );
        assert_eq!(stats.plan[0].actual_cost, stats.actual_cost);
    }
    let by_length = s
        .prepare("SELECT count(*) FROM t WHERE $1::bigint <= length(b) AND bit_length(b) < 128")
        .unwrap();
    // Odd, non-NULL rows have 16 bytes. Every even, present row
    // holds one or two digits. Reuse must pick up the current threshold.
    for min in [1, 2, i64::MAX, i64::MIN] {
        let mut q = s.query(&by_length, &[Value::Int(min)]).unwrap();
        let rows = q.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
        let want = (1..=700)
            .filter(|n| n % 13 != 0 && n % 2 == 0 && (n % 37).to_string().len() as i64 >= min)
            .count();
        assert_eq!(rows[0][0].render(), want.to_string());
        let stats = q.stats();
        assert!(
            stats.paths.iter().any(|p| p.path == "aggregate/packed"
                && p.rows == Some(700)
                && p.materialized_rows == Some(0)),
            "{:?}",
            stats.paths
        );
        let filter = stats.plan.iter().find(|p| p.node == "Filter").unwrap();
        assert_eq!(
            (filter.input_rows, filter.actual_rows),
            (Some(700), Some(want as u64))
        );
        assert_eq!(stats.plan[0].actual_cost, stats.actual_cost);
    }
    for sql in [
        "SELECT a,count(*),count(a) FROM t GROUP BY a ORDER BY a",
        "SELECT b,count(b),sum(n) FROM t WHERE id>10 GROUP BY b HAVING count(*)>1 ORDER BY b",
        "SELECT b,n,a,count(*) FROM t GROUP BY b,n,a ORDER BY b,n,a",
    ] {
        s.set_work_mem(crate::Limit::At(1 << 20)).unwrap();
        let mut q = s.query(sql, &[]).unwrap();
        let actual = q.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
        let stats = q.stats();
        assert!(
            stats
                .paths
                .iter()
                .any(|p| p.path == "group/typed" && p.materialized_rows == Some(0)),
            "{sql}: {:?}",
            stats.paths
        );
        assert_eq!(stats.plan[0].actual_cost, stats.actual_cost);

        s.set_work_mem(crate::Limit::At(1024)).unwrap();
        let mut spilled = s.query(sql, &[]).unwrap();
        let expected = spilled.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
        assert_eq!(actual, expected, "{sql}");
        assert_eq!(stats.plan, spilled.stats().plan, "{sql}");
    }
}

#[test]
fn execution_paths_buffered_float_groups() {
    let path = tmp("paths-float-groups.jed");
    let _ = std::fs::remove_file(&path);
    {
        let db = Database::create(&path, CreateOptions::default()).unwrap();
        let mut s = db.session(SessionOptions::default()).unwrap();
        s.execute(
            "CREATE TABLE t(id i32 PRIMARY KEY, k i32, v i32, x real, y double precision)",
            &[],
        )
        .unwrap();
        s.execute(
            "INSERT INTO t SELECT g,CASE WHEN g%41=0 THEN NULL ELSE g%37 END,g%113-56, \
             CASE WHEN g%19=0 THEN NULL ELSE (g-300)::real END, \
             CASE WHEN g%11=0 THEN NULL ELSE (g%101-50)::double precision END \
             FROM generate_series(1,700) AS g",
            &[],
        )
        .unwrap();
    }
    let db = Database::open(&path).unwrap();
    let mut s = db
        .session(SessionOptions {
            capture_paths: true,
            capture_plan: true,
            max_cost: crate::Limit::At(100_000),
            lifetime_max_cost: crate::Limit::At(1_000_000),
            max_query_memory_bytes: crate::Limit::At(1 << 20),
            ..Default::default()
        })
        .unwrap();
    let direct = [
        "SELECT k,count(x),sum(x),avg(x),min(x),max(x),count(y),sum(y),avg(y),min(y),max(y) \
         FROM t GROUP BY k ORDER BY k",
        "SELECT k,count(*),sum(v),avg(y),min(y),max(x),count(x),avg(x),sum(x) \
         FROM t WHERE v>20 GROUP BY k ORDER BY k",
        "SELECT k,count(x*x),sum(x*x),avg(x*x),min(x*x),max(x*x),min(y),max(y) \
         FROM t WHERE y>=0.0 GROUP BY k ORDER BY k",
    ];
    let typed = [
        "SELECT (k/3%7)::text,k,count(*),count(v),sum(v),min(v),max(v) \
         FROM t GROUP BY 1,2 ORDER BY 1,2 LIMIT 10",
        "SELECT lower('TAG'||k::text),count(*),sum(v) FROM t GROUP BY 1 ORDER BY 1",
        "SELECT '東京'||k::text,sum(z) FROM (SELECT k,v+1 AS z FROM t) d GROUP BY 1 ORDER BY 1",
        "SELECT y::text,count(*),sum(v) FROM t GROUP BY 1 ORDER BY 1 LIMIT 10",
        "WITH c AS MATERIALIZED (SELECT x,y FROM t) \
         SELECT x::text,count(*),sum(y) FROM c GROUP BY 1 ORDER BY 1 LIMIT 10",
        "WITH c AS MATERIALIZED (SELECT k,y FROM t) \
         SELECT k,count(y),sum(y),avg(y),min(y),max(y) FROM c GROUP BY k ORDER BY k LIMIT 10",
        "WITH c AS MATERIALIZED (SELECT k,v,x,y FROM t) \
         SELECT k,count(*),sum(x),avg(y),min(x),max(y),sum(v) FROM c GROUP BY k ORDER BY k",
        "WITH c AS MATERIALIZED (SELECT k,x,y FROM t) \
         SELECT k,count(*),sum(y) FROM c WHERE x>0 GROUP BY k ORDER BY k",
        "WITH c AS MATERIALIZED (SELECT id,k,x,y FROM t ORDER BY id DESC LIMIT 600 OFFSET 20) \
         SELECT k,count(*),sum(z),avg(z),min(z),max(z) \
         FROM (SELECT id,k,x*x+y AS z FROM c) d WHERE id>50 GROUP BY k ORDER BY k",
        "SELECT k,count(z),sum(z),avg(z),min(z),max(z) FROM (SELECT k,y+y AS z FROM t) d \
         GROUP BY k ORDER BY k",
        "SELECT k,j,count(*),sum(v),min(v),max(v) FROM \
         (SELECT id%13 AS k,id%7 AS j,x*x+y AS v FROM t) d GROUP BY k,j ORDER BY k,j",
    ];
    for (sql, path) in direct
        .into_iter()
        .map(|q| (q, "group/packed"))
        .chain(typed.into_iter().map(|q| (q, "group/typed")))
    {
        s.set_work_mem(crate::Limit::At(1 << 20)).unwrap();
        let mut q = s.query(sql, &[]).unwrap();
        let actual = q.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
        let stats = q.stats();
        assert!(
            stats
                .paths
                .iter()
                .any(|p| p.path == path && p.materialized_rows == Some(0)),
            "{sql}: {:?}",
            stats.paths
        );
        assert_eq!(stats.plan[0].actual_cost, stats.actual_cost);
        s.set_work_mem(crate::Limit::At(1024)).unwrap();
        let mut spilled = s.query(sql, &[]).unwrap();
        let expected = spilled.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
        assert_eq!(actual, expected, "{sql}");
        assert_eq!(stats.plan, spilled.stats().plan, "{sql}");
    }
    s.set_work_mem(crate::Limit::At(1 << 20)).unwrap();
    for sql in [
        "SELECT count(*),sum(y),avg(y),min(y),max(y) FROM t WHERE y>=0.0",
        "SELECT count(x*x),sum(x*x),avg(x*x),min(x*x),max(x*x) FROM t",
    ] {
        let mut q = s.query(sql, &[]).unwrap();
        let rows = q.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
        assert_eq!(rows.len(), 1);
        let stats = q.stats();
        assert_eq!(stats.plan[0].actual_cost, stats.actual_cost);
        assert!(
            stats.paths.iter().any(|p| p.path == "aggregate/typed"
                && p.rows == Some(700)
                && p.materialized_rows == Some(0)),
            "{sql}: {:?}",
            stats.paths
        );
    }
    // The intermediate v, w and z slots occupy different positions from
    // their source columns. Descending order visits NaN, NULL and -0.
    s.execute(
        "INSERT INTO t VALUES (701,0,0,3,0),(702,0,0,'-0','-0'), \
         (703,0,0,NULL,0),(704,0,0,'NaN',0),(705,0,0,1,0)",
        &[],
    )
    .unwrap();
    let mut q = s
        .query(
            "SELECT count(*),min(z) FROM \
             (SELECT w+w AS z FROM \
               (SELECT v+y AS w FROM \
                 (SELECT y,x*x+y AS v FROM t ORDER BY id DESC LIMIT 5) a \
                WHERE v>0 LIMIT 5) b WHERE w>0 OFFSET 1) c WHERE z>5",
            &[],
        )
        .unwrap();
    let values = q.by_ref().collect::<jed::Result<Vec<_>>>().unwrap();
    assert_eq!(values, vec![vec![Value::Int(2), Value::Float64(18.0)]]);
    let stats = q.stats();
    assert_eq!(stats.plan[0].actual_cost, stats.actual_cost);
    assert!(
        stats
            .paths
            .iter()
            .any(|p| p.path == "aggregate/typed" && p.materialized_rows == Some(0)),
        "{:?}",
        stats.paths
    );
}

#[test]
fn execution_paths_dense_integer() {
    let path = tmp("paths-packed.jed");
    let _ = std::fs::remove_file(&path);
    {
        let db = Database::create(&path, CreateOptions::default()).unwrap();
        let mut s = db.session(SessionOptions::default()).unwrap();
        s.execute("CREATE TABLE t(id i32 PRIMARY KEY, v i32)", &[])
            .unwrap();
        s.execute(
            "INSERT INTO t SELECT g, g * 179 % 60001 - 30000 FROM generate_series(1, 10000) AS g",
            &[],
        )
        .unwrap();
    }
    let db = Database::open(&path).unwrap();
    let mut s = db
        .session(SessionOptions {
            capture_paths: true,
            capture_plan: true,
            max_cost: crate::Limit::At(100_000),
            lifetime_max_cost: crate::Limit::At(1_000_000),
            max_query_memory_bytes: crate::Limit::At(1 << 20),
            ..Default::default()
        })
        .unwrap();
    let mut rows = s
        .query("SELECT count(*), sum(v) FROM t WHERE v >= 0", &[])
        .unwrap();
    rows.next().unwrap().unwrap();
    assert!(rows.stats().paths.is_empty());
    assert!(rows.next().is_none());
    let stats = rows.stats();
    assert_eq!(stats.plan[0].actual_cost, stats.actual_cost);
    let reduce = stats
        .paths
        .iter()
        .find(|p| p.path == "aggregate/packed")
        .unwrap();
    assert_eq!(reduce.rows, Some(10_000));
    assert_eq!(reduce.materialized_rows, Some(0));
    let decode = stats
        .paths
        .iter()
        .find(|p| p.path == "decode/integer")
        .unwrap();
    assert!(decode.calls > 1);
    assert_eq!(decode.rows, Some(10_000));
    assert_eq!(decode.decoded_bytes, Some(20_000));

    // One decode feeds the predicate, up to two keys and the original
    // aggregate operand. The logical plan still charges each expression.
    for sql in [
        "SELECT v/1000,count(*),sum(v) FROM t GROUP BY v/1000",
        "SELECT v/1000,count(*),sum(v) FROM t WHERE v>=0 GROUP BY v/1000",
        "SELECT v%3,v/1000,count(*),sum(v) FROM t GROUP BY v%3,v/1000",
        "SELECT CASE WHEN v=0 THEN 0 ELSE 12/v END,count(*),sum(v) FROM t GROUP BY 1",
        "SELECT v%3,CASE WHEN v<>0 THEN 12/v END,count(*),sum(v) FROM t GROUP BY 1,2",
    ] {
        let mut rows = s.query(sql, &[]).unwrap();
        for row in &mut rows {
            row.unwrap();
        }
        let stats = rows.stats();
        assert_eq!(stats.plan[0].actual_cost, stats.actual_cost);
        let group = stats
            .paths
            .iter()
            .find(|p| p.path == "group/packed")
            .unwrap();
        assert_eq!(
            (group.rows, group.materialized_rows),
            (Some(10_000), Some(0))
        );
        let decode = stats
            .paths
            .iter()
            .find(|p| p.path == "decode/integer")
            .unwrap();
        assert_eq!(
            (decode.rows, decode.decoded_bytes),
            (Some(10_000), Some(20_000))
        );
    }
}
