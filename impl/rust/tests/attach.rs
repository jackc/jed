//! Host-attached databases — the `Database::attach`/`detach` host API (spec/design/attached-databases.md
//! §4/§6, Slices 1b + 2). These are the behaviors the shared corpus CANNOT express (it is single-handle
//! SQL-in/rows-out and cannot call `db.attach` — CLAUDE.md §10): the attach/detach lifecycle, the
//! read-only write-rejection (25006), detach-in-use (55006), reserved/duplicate names (42710), unknown
//! detach (42704), and — for FILE attachments (Slice 2) — cross-file read/join, read-write durability
//! across a standalone reopen, the one-durable-writer rule (0A000), page-size independence, and
//! missing-file (58P01). The in-memory SQL routing lives in the corpus (suites/attach/in_memory.test);
//! file durability / reopen is inherently a per-core host test (out of corpus reach). Mirrors
//! impl/go/attach_test.go and impl/ts/tests/attach.test.ts.

use std::path::PathBuf;

use jed::value::Value;
use jed::{
    AttachSource, CreateOptions, Database, MemoryOptions, OpenOptions, Session, SessionOptions,
};

/// A path under Cargo's per-test temp dir (never the repo tree), matching tests/api.rs.
fn tmp(name: &str) -> PathBuf {
    let path = PathBuf::from(env!("CARGO_TARGET_TMPDIR")).join(name);
    let _ = std::fs::remove_file(&path);
    path
}

/// Create a fresh single-file database at `path` with page size `page_size` (0 → default), run each
/// statement (autocommitting durably), and close it — the reusable fixture for the file-attach tests
/// (a self-describing jed file another handle can attach). Returns `path`.
fn make_file_db(path: PathBuf, page_size: u32, stmts: &[&str]) -> PathBuf {
    let db = Database::create(
        &path,
        CreateOptions {
            page_size,
            open: OpenOptions {
                skip_fsync: true,
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .expect("create file db");
    let mut s = db.session(SessionOptions::default()).unwrap();
    for sql in stmts {
        exec(&mut s, sql);
    }
    s.close();
    db.close().expect("close file db");
    path
}

/// Query a single-column text result on a session (draining + dropping the cursor).
fn query_strs(s: &mut Session, sql: &str) -> Vec<String> {
    s.query(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()))
        .map(|r| r.map(jed::Row::into_values))
        .collect::<Result<Vec<Vec<Value>>, _>>()
        .unwrap()
        .iter()
        .map(|r| match &r[0] {
            Value::Text(t) => t.clone(),
            other => panic!("expected text, got {other:?}"),
        })
        .collect()
}

/// Run a statement on a session and fail the test on error.
fn exec(s: &mut Session, sql: &str) {
    s.query_outcome(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()));
}

/// Run a statement expected to fail and return its SQLSTATE.
fn err_code(s: &mut Session, sql: &str) -> String {
    s.query_outcome(sql, &[])
        .expect_err(&format!("{sql:?}: expected an error"))
        .code()
        .to_string()
}

/// Query a single-column integer result on a session, draining + dropping the cursor (releasing its
/// reader pin — a live cursor would hold the roots and block a subsequent detach).
fn query_ints(s: &mut Session, sql: &str) -> Vec<i64> {
    let rows: Vec<Vec<Value>> = s
        .query(sql, &[])
        .unwrap_or_else(|e| panic!("{sql:?}: {}", e.message()))
        .map(|r| r.map(jed::Row::into_values))
        .collect::<Result<_, _>>()
        .unwrap();
    rows.iter()
        .map(|r| match &r[0] {
            Value::Int(n) => *n,
            other => panic!("expected an i64, got {other:?}"),
        })
        .collect()
}

fn mem_db() -> Database {
    Database::create_memory(MemoryOptions::default()).unwrap()
}

/// Drives the whole single-handle arc: attach an in-memory database, create + populate a table in it
/// by qualifier, read it back, then detach it (making it unreachable again).
#[test]
fn attach_lifecycle() {
    let db = mem_db();
    db.attach("mydb", AttachSource::memory(), false)
        .expect("attach");
    let mut s = db.session(SessionOptions::default()).unwrap();
    exec(&mut s, "CREATE TABLE mydb.t (id i32 PRIMARY KEY, v i32)");
    exec(&mut s, "INSERT INTO mydb.t VALUES (1, 10), (2, 20)");

    assert_eq!(
        query_ints(&mut s, "SELECT v FROM mydb.t ORDER BY id"),
        vec![10, 20]
    );

    // The committed attachment change is visible to a freshly-minted session over the same handle
    // (the roots.attached publish, §5) — proves the commit published a new attached root.
    let mut s2 = db.session(SessionOptions::default()).unwrap();
    assert_eq!(
        query_ints(&mut s2, "SELECT v FROM mydb.t WHERE id = 1"),
        vec![10]
    );

    db.detach("mydb").expect("detach");
    // After detach the qualifier is unknown again (42P01).
    let mut s3 = db.session(SessionOptions::default()).unwrap();
    assert_eq!(err_code(&mut s3, "SELECT v FROM mydb.t"), "42P01");
}

/// Main and attached databases carry independent working roots. Pin both through write-transaction
/// cursors, churn their rightmost leaves, and prove neither old root nor either database aliases the
/// other's mutation state. Rollback must restore both committed roots together.
#[test]
fn attachment_working_roots_and_cursors_do_not_alias() {
    let db = mem_db();
    db.attach("work", AttachSource::memory(), false)
        .expect("attach");
    let mut s = db.session(SessionOptions::default()).unwrap();
    exec(&mut s, "CREATE TABLE t (id i32 PRIMARY KEY, v i32)");
    exec(&mut s, "CREATE TABLE work.t (id i32 PRIMARY KEY, v i32)");
    exec(&mut s, "INSERT INTO t VALUES (1, 10), (2, 20), (3, 30)");
    exec(
        &mut s,
        "INSERT INTO work.t VALUES (1, 100), (2, 200), (3, 300)",
    );

    s.execute("BEGIN READ WRITE", &[])
        .map(|_| ())
        .expect("begin");
    let mut main_pin = s.query("SELECT id, v FROM t ORDER BY id", &[]).unwrap();
    let mut work_pin = s
        .query("SELECT id, v FROM work.t ORDER BY id", &[])
        .unwrap();
    assert_eq!(
        main_pin
            .next()
            .transpose()
            .unwrap()
            .map(jed::Row::into_values),
        Some(vec![Value::Int(1), Value::Int(10)])
    );
    assert_eq!(
        work_pin
            .next()
            .transpose()
            .unwrap()
            .map(jed::Row::into_values),
        Some(vec![Value::Int(1), Value::Int(100)])
    );

    for id in 4..=40 {
        exec(&mut s, &format!("INSERT INTO t VALUES ({id}, {})", id * 10));
        exec(
            &mut s,
            &format!("INSERT INTO work.t VALUES ({id}, {})", id * 100),
        );
    }
    assert_eq!(query_ints(&mut s, "SELECT count(*) FROM t"), vec![40]);
    assert_eq!(query_ints(&mut s, "SELECT count(*) FROM work.t"), vec![40]);

    assert_eq!(
        (&mut main_pin).collect::<Result<Vec<_>, _>>().unwrap(),
        vec![
            vec![Value::Int(2), Value::Int(20)],
            vec![Value::Int(3), Value::Int(30)]
        ]
    );
    assert_eq!(
        (&mut work_pin).collect::<Result<Vec<_>, _>>().unwrap(),
        vec![
            vec![Value::Int(2), Value::Int(200)],
            vec![Value::Int(3), Value::Int(300)]
        ]
    );
    main_pin.close();
    work_pin.close();
    drop(main_pin);
    drop(work_pin);

    s.rollback().expect("rollback");
    let mut fresh = db.session(SessionOptions::default()).unwrap();
    assert_eq!(query_ints(&mut fresh, "SELECT count(*) FROM t"), vec![3]);
    assert_eq!(
        query_ints(&mut fresh, "SELECT count(*) FROM work.t"),
        vec![3]
    );
    assert_eq!(
        query_ints(&mut fresh, "SELECT v FROM t WHERE id = 3"),
        vec![30]
    );
    assert_eq!(
        query_ints(&mut fresh, "SELECT v FROM work.t WHERE id = 3"),
        vec![300]
    );
}

/// A read-only attachment rejects every write (DML + DDL) with 25006 before any I/O (§4), while a
/// bare/main write is unaffected.
#[test]
fn attach_read_only_rejects_writes() {
    let db = mem_db();
    db.attach("ro", AttachSource::memory(), true)
        .expect("attach read-only");
    let mut s = db.session(SessionOptions::default()).unwrap();
    for sql in [
        "CREATE TABLE ro.t (id i32 PRIMARY KEY)",
        "CREATE INDEX ix ON ro.t (id)",
        "DROP INDEX ro.ix",
        "INSERT INTO ro.t VALUES (1)",
        "UPDATE ro.t SET id = 2",
        "DELETE FROM ro.t",
    ] {
        assert_eq!(err_code(&mut s, sql), "25006", "{sql:?}");
    }
    // A write to main is unaffected by a read-only attachment elsewhere.
    exec(&mut s, "CREATE TABLE keep (id i32 PRIMARY KEY)");
}

/// Detaching while a live reader session pins the committed roots is 55006 (object_in_use); once the
/// reader closes, the detach succeeds (§4/§5, the reader-liveness watermark — a reader pins the whole
/// roots, so it pins every attachment).
#[test]
fn detach_in_use_is_55006() {
    let db = mem_db();
    db.attach("mydb", AttachSource::memory(), false)
        .expect("attach");
    let mut reader = db.read_session(); // pins the committed roots in the live registry
    let err = db
        .detach("mydb")
        .expect_err("detach while a reader is live should fail");
    assert_eq!(err.code(), "55006");
    reader.close(); // drains the pin
    db.detach("mydb").expect("detach after reader closed");
}

/// A reserved name (main/temp) or an already-attached name is 42710 (exact names); detaching an unknown / reserved
/// database is 42704.
#[test]
fn attach_name_errors() {
    let db = mem_db();
    db.attach("mydb", AttachSource::memory(), false)
        .expect("attach");
    for name in ["main", "temp", "mydb"] {
        let err = db
            .attach(name, AttachSource::memory(), false)
            .expect_err(&format!("attach {name:?} should fail"));
        assert_eq!(err.code(), "42710", "{name:?}");
    }
    // Host-API names are exact (grammar.md §3): a different letter case is a different name, so it
    // collides with neither a reserved scope nor an existing attachment.
    for name in ["MAIN", "Temp", "MyDB"] {
        db.attach(name, AttachSource::memory(), false)
            .unwrap_or_else(|e| panic!("attach {name:?}: {}", e.message()));
    }
    for name in ["nope", "main", "temp"] {
        let err = db
            .detach(name)
            .expect_err(&format!("detach {name:?} should fail"));
        assert_eq!(err.code(), "42704", "{name:?}");
    }
}

/// Attach an existing file database read-only, join a local table against it, and confirm every write
/// to it is 25006 (the natural reference-database mode, attached-databases.md §4, Slice 2). Reads fault
/// the attached file's pages through its own pager.
#[test]
fn attach_file_read_only_cross_read() {
    let refdb = make_file_db(
        tmp("ref_ro.jed"),
        0,
        &[
            "CREATE TABLE city (id i32 PRIMARY KEY, name text)",
            "INSERT INTO city VALUES (1, 'Ada'), (2, 'Bos')",
        ],
    );
    let db = mem_db();
    db.attach("ref", AttachSource::file(&refdb), true)
        .expect("attach file read-only");
    let mut s = db.session(SessionOptions::default()).unwrap();
    exec(
        &mut s,
        "CREATE TABLE visit (city_id i32 PRIMARY KEY, n i32)",
    );
    exec(&mut s, "INSERT INTO visit VALUES (1, 7), (2, 9)");

    // A cross-FILE join: local `visit` against the read-only attached file's `city`.
    assert_eq!(
        query_strs(
            &mut s,
            "SELECT c.name FROM visit v JOIN ref.city c ON c.id = v.city_id ORDER BY c.id"
        ),
        vec!["Ada".to_string(), "Bos".to_string()]
    );

    // Every write to the read-only attachment is 25006, before any I/O.
    for sql in [
        "CREATE TABLE ref.t (id i32 PRIMARY KEY)",
        "INSERT INTO ref.city VALUES (3, 'Cai')",
        "UPDATE ref.city SET name = 'x'",
        "DELETE FROM ref.city",
    ] {
        assert_eq!(err_code(&mut s, sql), "25006", "{sql:?}");
    }
    s.close();
    db.detach("ref").expect("detach");
}

/// Attach a file read-write, create+populate a table in it by qualifier, detach, then open that file
/// STANDALONE and confirm the writes are durable (attached-databases.md §5 — a file attachment commits
/// durably through its own pager + alternating meta slot + fsync).
#[test]
fn attach_file_read_write_persists_across_reopen() {
    let work = make_file_db(tmp("work_rw.jed"), 0, &[]); // an empty writable file to attach
    let db = mem_db();
    db.attach("work", AttachSource::file(&work), false)
        .expect("attach file read-write");
    let mut s = db.session(SessionOptions::default()).unwrap();
    exec(
        &mut s,
        "CREATE TABLE work.acct (id i32 PRIMARY KEY, bal i32)",
    );
    exec(&mut s, "INSERT INTO work.acct VALUES (1, 100), (2, 200)");
    exec(&mut s, "CREATE INDEX acct_bal ON work.acct (bal)");
    s.close();
    db.detach("work").expect("detach");
    db.close().expect("close");

    // Reopen the attached file on its own — the rows must be there (durable + self-describing).
    let reopened = Database::open_with_options(
        &work,
        OpenOptions {
            skip_fsync: true,
            ..OpenOptions::default()
        },
    )
    .expect("reopen attached file standalone");
    let mut rs = reopened.session(SessionOptions::default()).unwrap();
    assert_eq!(
        query_ints(&mut rs, "SELECT bal FROM acct ORDER BY id"),
        vec![100, 200]
    );
    // The index persisted too (introspection — the catalog carries it).
    let tbl = reopened.table("acct").expect("acct table");
    assert_eq!(tbl.indexes.len(), 1);
    assert_eq!(tbl.indexes[0].name, "acct_bal");
}

/// DELETE/UPDATE/INSERT index maintenance on an ATTACHED file's composite-column table must resolve
/// the composite column through the ATTACHED file's OWN type catalog (the store's cached col_types),
/// NOT the main database's catalog. The main handle here has no `addr` type; index maintenance keys
/// through `store.col_types()` scoped by the statement's database, so it stays correct. (This mirrors
/// the Go/TS regression where the wrappers re-resolved against the main catalog and crashed —
/// impl/go/attach_test.go TestAttachFileCompositeColumnDML / impl/ts/tests/attach.test.ts.)
#[test]
fn attach_file_composite_column_dml() {
    // A standalone file whose OWN catalog defines the composite type `addr` and an indexed
    // composite-column table — the type is absent from the main database that attaches it.
    let work = make_file_db(
        tmp("work_composite.jed"),
        0,
        &[
            "CREATE TYPE addr AS (street text, zip i32)",
            "CREATE TABLE loc (id i32 PRIMARY KEY, home addr, note i32)",
            "CREATE INDEX loc_home ON loc (home)",
            "INSERT INTO loc VALUES (1, ROW('Main', 5), 100), (2, ROW('Elm', 9), 200), (3, ROW('Oak', 1), 300)",
        ],
    );
    let db = mem_db(); // the main database has no `addr` type
    db.attach("work", AttachSource::file(&work), false)
        .expect("attach file read-write");
    let mut s = db.session(SessionOptions::default()).unwrap();
    // Each maintains the composite `loc_home` index, encoding the composite `home` column (§2.15).
    exec(&mut s, "DELETE FROM work.loc WHERE id = 2");
    exec(&mut s, "UPDATE work.loc SET note = 999 WHERE id = 3"); // recomputes loc_home (home unchanged)
    exec(
        &mut s,
        "INSERT INTO work.loc VALUES (4, ROW('Elm', 9), 400)",
    );
    assert_eq!(
        query_ints(&mut s, "SELECT id FROM work.loc ORDER BY id"),
        vec![1, 3, 4]
    );
    s.close();
    db.detach("work").expect("detach");
}

/// A transaction may write at most one FILE-backed database (§5). With a FILE main and a read-write
/// FILE attachment, a block that writes BOTH is 0A000 at COMMIT and commits nothing; writing either one
/// alone succeeds. In-memory attachments never count against the slot.
#[test]
fn attach_file_one_durable_writer() {
    let main_path = make_file_db(
        tmp("main_odw.jed"),
        0,
        &["CREATE TABLE m (id i32 PRIMARY KEY)"],
    );
    let extra = make_file_db(
        tmp("extra_odw.jed"),
        0,
        &["CREATE TABLE e (id i32 PRIMARY KEY)"],
    );

    let db = Database::open_with_options(
        &main_path,
        OpenOptions {
            skip_fsync: true,
            ..OpenOptions::default()
        },
    )
    .expect("open file main");
    db.attach("extra", AttachSource::file(&extra), false)
        .expect("attach extra file");
    let mut s = db.session(SessionOptions::default()).unwrap();
    s.execute("BEGIN READ WRITE", &[])
        .map(|_| ())
        .expect("begin");
    exec(&mut s, "INSERT INTO m VALUES (1)"); // main (file) dirtied
    exec(&mut s, "INSERT INTO extra.e VALUES (1)"); // a SECOND durable (file) database dirtied
    assert_eq!(
        s.commit()
            .expect_err("commit writing two durable databases should fail")
            .code(),
        "0A000"
    );
    // Nothing was committed — both files are still empty of the attempted rows.
    assert_eq!(query_ints(&mut s, "SELECT count(*) FROM m"), vec![0]);
    assert_eq!(query_ints(&mut s, "SELECT count(*) FROM extra.e"), vec![0]);

    // Writing each durable database ALONE (its own autocommit statement) is fine.
    exec(&mut s, "INSERT INTO m VALUES (2)");
    exec(&mut s, "INSERT INTO extra.e VALUES (2)");
    assert_eq!(query_ints(&mut s, "SELECT id FROM m"), vec![2]);
    assert_eq!(query_ints(&mut s, "SELECT id FROM extra.e"), vec![2]);
    s.close();
    db.detach("extra").expect("detach");
}

/// The slot counts only FILE databases: an IN-MEMORY main plus a read-write FILE attachment is ONE
/// durable writer, so a block writing both commits cleanly (§5).
#[test]
fn attach_file_with_memory_main_multi_write() {
    let work = make_file_db(
        tmp("work_mm.jed"),
        0,
        &["CREATE TABLE w (id i32 PRIMARY KEY)"],
    );
    let db = mem_db(); // in-memory main — not durable
    db.attach("work", AttachSource::file(&work), false)
        .expect("attach");
    let mut s = db.session(SessionOptions::default()).unwrap();
    exec(&mut s, "CREATE TABLE local (id i32 PRIMARY KEY)");
    s.execute("BEGIN READ WRITE", &[])
        .map(|_| ())
        .expect("begin");
    exec(&mut s, "INSERT INTO local VALUES (1)"); // in-memory main (free)
    exec(&mut s, "INSERT INTO work.w VALUES (1)"); // the one durable writer
    s.commit()
        .expect("memory-main + one file attachment should commit");
    assert_eq!(query_ints(&mut s, "SELECT id FROM work.w"), vec![1]);
    s.close();
    db.detach("work").expect("detach");
}

/// An attached file keeps its OWN page space (§2): attaching a file created at a non-default page size
/// and writing into it serializes at THAT page size, verified by a standalone reopen. Guards the CREATE
/// TABLE / CREATE INDEX page-size routing (`attach_page_size`).
#[test]
fn attach_file_page_size_independent() {
    let small = make_file_db(tmp("small_ps.jed"), 256, &[]); // a 256-byte-page file, unlike default main
    let db = mem_db();
    db.attach("small", AttachSource::file(&small), false)
        .expect("attach");
    let mut s = db.session(SessionOptions::default()).unwrap();
    exec(
        &mut s,
        "CREATE TABLE small.grid (id i32 PRIMARY KEY, v i32)",
    );
    // Enough rows to force at least one leaf split at the small page size (its own page space).
    for i in 1..=40 {
        exec(
            &mut s,
            &format!("INSERT INTO small.grid VALUES ({i}, {})", i * i),
        );
    }
    s.close();
    db.detach("small").expect("detach");
    db.close().expect("close");

    let reopened = Database::open_with_options(
        &small,
        OpenOptions {
            skip_fsync: true,
            ..OpenOptions::default()
        },
    )
    .expect("reopen small-page file");
    assert_eq!(reopened.page_size(), 256);
    let mut rs = reopened.session(SessionOptions::default()).unwrap();
    // sum of i*i for i in 1..=40 = 22140.
    assert_eq!(query_ints(&mut rs, "SELECT count(*) FROM grid"), vec![40]);
    assert_eq!(query_ints(&mut rs, "SELECT sum(v) FROM grid"), vec![22140]);
}

/// Detaching a file releases it, so the same file can be attached again.
#[test]
fn attach_file_reattach() {
    let refdb = make_file_db(
        tmp("ref_reattach.jed"),
        0,
        &[
            "CREATE TABLE t (id i32 PRIMARY KEY)",
            "INSERT INTO t VALUES (1)",
        ],
    );
    let db = mem_db();
    for _ in 0..3 {
        db.attach("ref", AttachSource::file(&refdb), true)
            .expect("attach");
        let mut s = db.session(SessionOptions::default()).unwrap();
        assert_eq!(query_ints(&mut s, "SELECT id FROM ref.t"), vec![1]);
        s.close();
        db.detach("ref").expect("detach");
    }
}

/// Attaching a nonexistent file surfaces the same host/file code as opening main (§11 / hosts.md §4);
/// the failed attach leaves no registry entry.
#[test]
fn attach_file_missing_is_58p01() {
    let db = mem_db();
    let missing = tmp("nope_attach.jed");
    assert_eq!(
        db.attach("x", AttachSource::file(&missing), true)
            .expect_err("attach missing file should fail")
            .code(),
        "58P01"
    );
    // The name is free after the failed attach.
    db.attach("x", AttachSource::memory(), false)
        .expect("re-attach after failed file attach");
}

/// A host-API attach name is taken VERBATIM as an exact name (grammar.md §3): `attach("Reports")` is
/// reached from SQL only by the quoted `"Reports"` qualifier, while a bare `reports` / `REPORTS` folds
/// to `reports` and names nothing; `attach("reports")` is reached by any bare spelling.
#[test]
fn attach_names_are_exact() {
    let db = mem_db();
    db.attach("Reports", AttachSource::memory(), false)
        .expect("attach");
    let mut s = db.session(SessionOptions::default()).unwrap();
    exec(
        &mut s,
        "CREATE TABLE \"Reports\".sales (id i32 PRIMARY KEY)",
    );
    exec(&mut s, "INSERT INTO \"Reports\".sales VALUES (1)");
    assert_eq!(
        query_ints(&mut s, "SELECT id FROM \"Reports\".sales"),
        vec![1]
    );
    assert_eq!(
        err_code(&mut s, "SELECT id FROM Reports.sales"),
        "42P01",
        "a bare qualifier folds to reports"
    );
    db.attach("reports", AttachSource::memory(), false)
        .expect("a lowercase attach name is distinct from Reports");
    exec(&mut s, "CREATE TABLE REPORTS.sales (id i32 PRIMARY KEY)");
    exec(&mut s, "INSERT INTO Reports.sales VALUES (2)");
    assert_eq!(query_ints(&mut s, "SELECT id FROM reports.sales"), vec![2]);
    assert_eq!(
        query_ints(&mut s, "SELECT id FROM \"Reports\".sales"),
        vec![1]
    );
}
