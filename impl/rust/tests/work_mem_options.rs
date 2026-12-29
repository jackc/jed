//! `OpenOptions.work_mem == 0` means "the default budget" (256 MiB), NOT "unlimited" — the zero value
//! must stay a safe finite budget so a bare `OpenOptions { work_mem: 0, .. }` does not silently disable
//! spill-to-disk. Unbounded / never-spill is reachable only at runtime via `set_work_mem(0)`. This pins
//! the options→session boundary that once diverged across cores (Go remapped `0`→default; Rust/TS passed
//! `0` through as unlimited). Host-API config surface + a deliberate cross-core alignment the corpus
//! cannot express → a per-core unit test (CLAUDE.md §10). Mirrors impl/go/workmem_options_test.go and
//! impl/ts/tests/work_mem_options.test.ts.

use std::path::PathBuf;

use jed::{
    CreateOptions, DEFAULT_WORK_MEM, Database, Engine, Locking, MemoryOptions, OpenOptions,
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
fn open_options_work_mem_zero_is_default_budget() {
    let path = seed("wm_boundary.jed");

    // unset ⇒ default
    let db = Engine::open_with_options(&path, OpenOptions::default()).unwrap();
    assert_eq!(db.session.work_mem, DEFAULT_WORK_MEM);

    // explicit 0 ⇒ default (NOT unlimited) — the regression guard
    let db = Engine::open_with_options(
        &path,
        OpenOptions {
            work_mem: crate::Limit::Default,
            ..Default::default()
        },
    )
    .unwrap();
    assert_eq!(db.session.work_mem, DEFAULT_WORK_MEM);

    // explicit budget passes through
    let db = Engine::open_with_options(
        &path,
        OpenOptions {
            work_mem: crate::Limit::At(1 << 20),
            ..Default::default()
        },
    )
    .unwrap();
    assert_eq!(db.session.work_mem, 1 << 20);
}

#[test]
fn set_work_mem_zero_is_unlimited() {
    // The unbounded/never-spill budget is still reachable — just at runtime, via the setter, never as a
    // bare-options zero value. options 0 ⇒ default; runtime 0 ⇒ unlimited.
    let path = seed("wm_setter.jed");
    let mut db = Engine::open(&path).unwrap();
    assert_eq!(db.session.work_mem, DEFAULT_WORK_MEM);
    db.session.set_work_mem(0);
    assert_eq!(db.session.work_mem, 0);
}

/// Every session minted from a handle reports the handle's `work_mem` (api.md §2.1, session.md §8)
/// unless its own options set one; the runtime setter's `0` stays "unlimited" (there is no
/// back-to-default setter input). Covers a created and a reopened file; an in-memory handle keeps the
/// default.
fn assert_handle_work_mem(db: &Database) {
    assert_eq!(
        db.session(SessionOptions::default()).unwrap().work_mem(),
        crate::Limit::At(1 << 20)
    );
    let explicit = db
        .session(SessionOptions {
            work_mem: crate::Limit::At(2 << 20),
            ..Default::default()
        })
        .unwrap();
    assert_eq!(explicit.work_mem(), crate::Limit::At(2 << 20));
    let mut s = db.session(SessionOptions::default()).unwrap();
    s.set_work_mem(crate::Limit::Unlimited).unwrap();
    assert_eq!(
        s.work_mem(),
        crate::Limit::Unlimited,
        "runtime 0 is unlimited, not the handle default"
    );
    // Read and write sessions mint from the handle too.
    assert_eq!(db.read_session().work_mem(), crate::Limit::At(1 << 20));
    let mut w = db.write_session();
    assert_eq!(w.work_mem(), crate::Limit::At(1 << 20));
    w.rollback().unwrap();
}

#[test]
fn sessions_inherit_handle_work_mem() {
    let path = PathBuf::from(env!("CARGO_TARGET_TMPDIR")).join("wm_handle_default.jed");
    let _ = std::fs::remove_file(&path);
    let open = OpenOptions {
        work_mem: crate::Limit::At(1 << 20),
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
        crate::Limit::effective((DEFAULT_WORK_MEM) as u64)
    );
}
