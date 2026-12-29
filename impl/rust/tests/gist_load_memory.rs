//! Host-only loading paths must not stage already committed GiST entries (§7).
use jed::{
    AttachSource, CreateOptions, Database, DeserializeOptions, Locking, MemoryOptions, OpenOptions,
    SessionOptions,
};

#[test]
fn gist_deserialize_has_no_pending_writes() {
    check_gist_load("deserialize");
}

#[test]
fn gist_attachment_has_no_pending_writes() {
    check_gist_load("attach");
}

fn check_gist_load(mode: &str) {
    let path = std::path::PathBuf::from(env!("CARGO_TARGET_TMPDIR"))
        .join(format!("gist_load_memory_{mode}.jed"));
    let _ = std::fs::remove_file(&path);
    let source = Database::create(
        &path,
        CreateOptions {
            open: OpenOptions {
                skip_fsync: true,
                locking: Locking::None,
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    let mut initial = source.session(SessionOptions::default()).unwrap();
    for sql in [
        "CREATE TABLE t (id i32 PRIMARY KEY, r i32range, EXCLUDE USING gist (r WITH &&))",
        "INSERT INTO t VALUES (1, '[1,5)')",
    ] {
        initial.execute(sql, &[]).unwrap();
    }
    initial.close();
    let image = source.serialize("main").unwrap();
    source.close().unwrap();
    let (db, name) = if mode == "deserialize" {
        (
            Database::deserialize(&image, DeserializeOptions::default()).unwrap(),
            "t",
        )
    } else {
        let db = Database::create_memory(MemoryOptions::default()).unwrap();
        db.attach(
            "aux",
            AttachSource::file(&path).locking(Locking::None),
            false,
        )
        .unwrap();
        (db, "aux.t")
    };
    let mut s = db
        .session(SessionOptions {
            max_query_memory_bytes: crate::Limit::At(1),
            ..Default::default()
        })
        .unwrap();
    // A point miss retains no input and stages nothing, including after load.
    s.execute(&format!("DELETE FROM {name} WHERE id = 99"), &[])
        .unwrap();
    let insert = format!("INSERT INTO {name} VALUES (2, '[10,20)')");
    assert_eq!(s.execute(&insert, &[]).unwrap_err().code(), "54P05");
    // One active GiST leaf and one visited entry, with no inherited balance.
    s.set_max_query_memory_bytes(crate::Limit::effective((8176 + 36) as u64))
        .unwrap();
    s.execute(&insert, &[]).unwrap();
    s.set_max_query_memory_bytes(crate::Limit::At(1)).unwrap();
    s.execute(&format!("DELETE FROM {name} WHERE id = 99"), &[])
        .unwrap();
    s.set_max_query_memory_bytes(crate::Limit::At(4096))
        .unwrap();
    let mut rows = s
        .query(&format!("SELECT count(*) FROM {name}"), &[])
        .unwrap();
    assert_eq!(
        rows.next().transpose().unwrap().map(jed::Row::into_values),
        Some(vec![jed::Value::Int(2)])
    );
    assert!(rows.next().is_none());
    drop(rows);
    // Attached SELECTs scan the table. Force a GiST probe through the
    // exclusion constraint to check the private tree between statements.
    // Allow for the pending row and index entry alongside the next edit.
    s.set_max_query_memory_bytes(crate::Limit::At(16384))
        .unwrap();
    s.execute("BEGIN", &[]).unwrap();
    s.execute(
        &format!("UPDATE {name} SET r = '[30,40)' WHERE id = 2"),
        &[],
    )
    .unwrap();
    s.execute(&format!("INSERT INTO {name} VALUES (3, '[10,20)')"), &[])
        .unwrap();
    let conflict = format!("INSERT INTO {name} VALUES (4, '[32,35)')");
    assert_eq!(s.execute(&conflict, &[]).unwrap_err().code(), "23P01");
    s.execute("ROLLBACK", &[]).unwrap();
    s.close();
    db.close().unwrap();
    std::fs::remove_file(&path).unwrap();
}
