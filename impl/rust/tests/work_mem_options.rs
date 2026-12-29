//! Work memory defaults, inheritance, validation and explicit unbounded mode.

use std::path::PathBuf;

use jed::{
    CreateOptions, DEFAULT_WORK_MEM, Database, Limit, Locking, MemoryOptions, OpenOptions,
    SessionOptions,
};

fn seed(name: &str) -> PathBuf {
    let path = PathBuf::from(env!("CARGO_TARGET_TMPDIR")).join(name);
    let _ = std::fs::remove_file(&path);
    // `create` writes the initial durable image immediately; the temporary handle drops → file closed.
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
    .unwrap();
    path
}

#[test]
fn open_options_validate_work_mem() {
    let path = seed("wm_boundary.jed");
    for (option, effective) in [
        (Limit::Default, Limit::At(DEFAULT_WORK_MEM as u64)),
        (Limit::Unlimited, Limit::Unlimited),
        (Limit::At(1 << 20), Limit::At(1 << 20)),
    ] {
        let db = Database::open_with_options(
            &path,
            OpenOptions {
                work_mem: option,
                ..Default::default()
            },
        )
        .unwrap();
        assert_eq!(
            db.session(Default::default()).unwrap().work_mem(),
            effective
        );
        db.close().unwrap();
    }
    let error = Database::open_with_options(
        &path,
        OpenOptions {
            work_mem: Limit::At(0),
            ..Default::default()
        },
    )
    .unwrap_err();
    assert_eq!(error.code(), "22023");
}

fn assert_handle_work_mem(db: &Database) {
    assert_eq!(
        db.session(SessionOptions::default()).unwrap().work_mem(),
        Limit::At(1 << 20)
    );
    let explicit = db
        .session(SessionOptions {
            work_mem: Limit::At(2 << 20),
            ..Default::default()
        })
        .unwrap();
    assert_eq!(explicit.work_mem(), Limit::At(2 << 20));
    let mut s = db.session(SessionOptions::default()).unwrap();
    s.set_work_mem(Limit::Unlimited).unwrap();
    assert_eq!(s.work_mem(), Limit::Unlimited);
    assert_eq!(s.set_work_mem(Limit::At(0)).unwrap_err().code(), "22023");
    assert_eq!(s.work_mem(), Limit::Unlimited);
    s.set_work_mem(Limit::Default).unwrap();
    assert_eq!(s.work_mem(), Limit::At(1 << 20));
    // Read and write sessions mint from the handle too.
    assert_eq!(db.read_session().work_mem(), Limit::At(1 << 20));
    let mut w = db.write_session().unwrap();
    assert_eq!(w.work_mem(), Limit::At(1 << 20));
    w.rollback().unwrap();
}

#[test]
fn sessions_inherit_handle_work_mem() {
    let path = PathBuf::from(env!("CARGO_TARGET_TMPDIR")).join("wm_handle_default.jed");
    let _ = std::fs::remove_file(&path);
    let open = OpenOptions {
        work_mem: Limit::At(1 << 20),
        locking: Locking::None,
        skip_fsync: true,
        ..Default::default()
    };
    let db = Database::create(
        &path,
        CreateOptions {
            open: open.clone(),
            ..Default::default()
        },
    )
    .unwrap();
    assert_handle_work_mem(&db);
    db.close().unwrap();

    let db = Database::open_with_options(&path, open).unwrap();
    assert_handle_work_mem(&db);
    db.close().unwrap();

    let mem = Database::create_memory(MemoryOptions::default()).unwrap();
    assert_eq!(
        mem.session(SessionOptions::default()).unwrap().work_mem(),
        Limit::At(DEFAULT_WORK_MEM as u64)
    );
}
