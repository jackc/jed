//! Integration tests for the jed-migrate crate, driven through the public API against the
//! shared `../testdata/` corpus (design.md §10).

use std::cell::RefCell;
use std::path::PathBuf;
use std::rc::Rc;

use jed::{Database, MemoryOptions, SessionOptions};
use jed_migrate::{
    MigrateError, Migrator, Options, load_migrations, load_migrations_from_entries, new_migration,
    resolve_targets,
};

fn testdata(sub: &str) -> PathBuf {
    PathBuf::from(env!("CARGO_MANIFEST_DIR"))
        .join("../testdata")
        .join(sub)
}

fn mem_db() -> Database {
    Database::create_memory(MemoryOptions::default()).expect("in-memory create is infallible")
}

/// Mint a throwaway session to read a scalar count, so tests need no `&mut Database`.
fn count(db: &Database, sql: &str) -> i64 {
    let mut s = db.session(SessionOptions::default()).unwrap();
    s.query_row(sql, (), |r| r.get::<i64>(0))
        .expect("query")
        .expect("one row")
}

/// The database's user tables via SQL — the `jed_` catalog relations are the introspection surface
/// (introspection.md §6); a host reads the schema through them, there is no host-API convenience.
/// `ORDER BY name` (byte order == the old lowercased order for these lowercase names).
fn table_names(db: &Database) -> Vec<String> {
    let mut s = db.session(SessionOptions::default()).unwrap();
    s.query_map("SELECT name FROM jed_tables ORDER BY name", (), |row| {
        Ok(row.clone())
    })
    .expect("query jed_tables")
    .iter()
    .map(|row| row.get::<String>(0).expect("read jed_tables.name"))
    .collect()
}

// ───────────────────────────── loading ─────────────────────────────

#[test]
fn loads_blog_set() {
    let migrations = load_migrations(&testdata("blog")).unwrap();
    assert_eq!(migrations.len(), 3);
    let names: Vec<&str> = migrations.iter().map(|m| m.name.as_str()).collect();
    assert_eq!(
        names,
        ["001_create_users", "002_add_posts", "003_add_email_index"]
    );
    for (i, m) in migrations.iter().enumerate() {
        assert_eq!(m.sequence, (i + 1) as u32);
        assert!(!m.is_irreversible(), "{} should be reversible", m.name);
        assert!(m.down.is_some());
    }
    assert!(migrations[0].up.contains("insert into users"));
    assert!(!migrations[0].down.as_ref().unwrap().contains("insert into"));
}

#[test]
fn loads_irreversible_set() {
    let migrations = load_migrations(&testdata("irreversible")).unwrap();
    assert_eq!(migrations.len(), 2);
    assert!(!migrations[0].is_irreversible());
    assert!(migrations[1].is_irreversible());
    assert!(migrations[1].down.is_none());
}

#[test]
fn ignores_non_migration_files() {
    let migrations = load_migrations(&testdata("ignored")).unwrap();
    assert_eq!(migrations.len(), 1, "non-matching files must be ignored");
    assert_eq!(migrations[0].name, "001_only");
}

#[test]
fn refuses_malformed_sets() {
    for sub in ["gap", "duplicate", "missing_one", "empty_up"] {
        let err = load_migrations(&testdata(&format!("malformed/{sub}")))
            .expect_err(&format!("{sub} should fail to load"));
        assert!(matches!(err, MigrateError::Load(_)), "{sub}: {err:?}");
    }
}

#[test]
fn embedded_source_loads_identically() {
    // The embedded loader produces the same result as the directory loader (design.md §7).
    let entries = &[
        (
            "001_create_users.sql",
            include_str!("../../testdata/blog/001_create_users.sql"),
        ),
        (
            "002_add_posts.sql",
            include_str!("../../testdata/blog/002_add_posts.sql"),
        ),
        (
            "003_add_email_index.sql",
            include_str!("../../testdata/blog/003_add_email_index.sql"),
        ),
        ("not_a_migration.txt", "ignored"),
    ];
    let embedded = load_migrations_from_entries(entries).unwrap();
    let from_dir = load_migrations(&testdata("blog")).unwrap();
    assert_eq!(embedded, from_dir);
}

// ───────────────────────────── the migrate walk ─────────────────────────────

#[test]
fn migrate_up_then_down_round_trips() {
    let db = mem_db();
    let migrations = load_migrations(&testdata("blog")).unwrap();
    let mut m = Migrator::new(&db, migrations, Options::default()).unwrap();

    assert_eq!(m.current_version().unwrap(), 0);
    assert_eq!(table_names(&db), vec!["schema_version"]);

    m.migrate().unwrap();
    assert_eq!(m.current_version().unwrap(), 3);
    assert_eq!(table_names(&db), vec!["posts", "schema_version", "users"]);

    m.migrate_to(0).unwrap();
    assert_eq!(m.current_version().unwrap(), 0);
    assert_eq!(table_names(&db), vec!["schema_version"]);

    // Back up again — proves the down halves truly reversed the schema.
    m.migrate().unwrap();
    assert_eq!(table_names(&db), vec!["posts", "schema_version", "users"]);
}

#[test]
fn migrate_stepwise_runs_multi_statement_up() {
    let db = mem_db();
    let migrations = load_migrations(&testdata("blog")).unwrap();
    let mut m = Migrator::new(&db, migrations, Options::default()).unwrap();
    for target in 1..=3 {
        m.migrate_to(target).unwrap();
        assert_eq!(m.current_version().unwrap(), target);
    }
    // 001's multi-statement up half seeded two users.
    assert_eq!(count(&db, "select count(*) from users"), 2);
}

#[test]
fn fast_path_is_a_noop() {
    let db = mem_db();
    let migrations = load_migrations(&testdata("blog")).unwrap();
    let mut m = Migrator::new(&db, migrations, Options::default()).unwrap();
    m.migrate().unwrap();
    m.migrate_to(3).unwrap();
    m.migrate().unwrap();
    assert_eq!(m.current_version().unwrap(), 3);
}

#[test]
fn bad_target_is_rejected() {
    let db = mem_db();
    let migrations = load_migrations(&testdata("blog")).unwrap();
    let mut m = Migrator::new(&db, migrations, Options::default()).unwrap();
    assert!(matches!(
        m.migrate_to(4),
        Err(MigrateError::BadVersion { .. })
    ));
}

#[test]
fn irreversible_down_fails_and_leaves_version_unmoved() {
    let db = mem_db();
    let migrations = load_migrations(&testdata("irreversible")).unwrap();
    let mut m = Migrator::new(&db, migrations, Options::default()).unwrap();
    m.migrate().unwrap();
    assert_eq!(m.current_version().unwrap(), 2);
    assert!(matches!(
        m.migrate_to(0),
        Err(MigrateError::Irreversible { .. })
    ));
    assert_eq!(m.current_version().unwrap(), 2, "version must be unmoved");
}

#[test]
fn migration_error_carries_context() {
    let db = mem_db();
    let migrations = vec![jed_migrate::Migration {
        sequence: 1,
        name: "001_bad".to_string(),
        up: "create table ok (id bigint primary key);\ninsert into nope (id) values (1);"
            .to_string(),
        down: None,
    }];
    let mut m = Migrator::new(&db, migrations, Options::default()).unwrap();
    let err = m.migrate().expect_err("should fail");
    match &err {
        MigrateError::Migration {
            name,
            direction,
            statement,
            ..
        } => {
            assert_eq!(name, "001_bad");
            assert_eq!(*direction, "up");
            assert!(!statement.is_empty());
        }
        other => panic!("expected MigrateError::Migration, got {other:?}"),
    }
    assert_eq!(err.sql_state(), Some("42P01")); // undefined table
    assert_eq!(m.current_version().unwrap(), 0, "rolled back");
    assert!(!table_names(&db).iter().any(|n| n == "ok"));
}

#[test]
fn in_script_transaction_control_is_rejected() {
    let db = mem_db();
    let migrations = load_migrations(&testdata("tx_control")).unwrap();
    let mut m = Migrator::new(&db, migrations, Options::default()).unwrap();
    let err = m.migrate().expect_err("should fail");
    assert_eq!(err.sql_state(), Some("0A000"));
    assert_eq!(m.current_version().unwrap(), 0, "rolled back");
}

#[test]
fn status_reports_progress() {
    let db = mem_db();
    let migrations = load_migrations(&testdata("blog")).unwrap();
    let mut m = Migrator::new(&db, migrations, Options::default()).unwrap();
    let s = m.status().unwrap();
    assert_eq!((s.current, s.target, s.pending), (0, 3, 3));
    m.migrate_to(2).unwrap();
    let s = m.status().unwrap();
    assert_eq!((s.current, s.target, s.pending), (2, 3, 1));
}

/// Run SQL on a throwaway session (outside the migrator).
fn exec(db: &Database, sql: &str) {
    db.session(SessionOptions::default())
        .unwrap()
        .execute_script(sql)
        .expect("execute_script");
}

#[test]
fn set_version_adopts_an_existing_database() {
    let db = mem_db();
    let migrations = load_migrations(&testdata("blog")).unwrap();
    let mut m = Migrator::new(&db, migrations, Options::default()).unwrap();
    // The database already has migration 001's schema, built outside the migrator.
    let up = m.migrations()[0].up.clone();
    exec(&db, &up);
    // Baseline at 1: records the version and runs nothing.
    m.set_version(1).unwrap();
    assert_eq!(m.current_version().unwrap(), 1);
    assert_eq!(table_names(&db), ["schema_version", "users"]);
    // Migrating from the baseline applies only 002 and 003.
    m.migrate().unwrap();
    assert_eq!(table_names(&db), ["posts", "schema_version", "users"]);
    // Setting the version back to 0 runs no down migration either.
    m.set_version(0).unwrap();
    assert_eq!(m.current_version().unwrap(), 0);
    assert_eq!(table_names(&db), ["posts", "schema_version", "users"]);
}

#[test]
fn set_version_range_and_repair() {
    let db = mem_db();
    let migrations = load_migrations(&testdata("blog")).unwrap();
    let mut m = Migrator::new(&db, migrations, Options::default()).unwrap();
    assert!(matches!(
        m.set_version(4),
        Err(MigrateError::BadVersion {
            whence: "target",
            ..
        })
    ));
    assert_eq!(m.current_version().unwrap(), 0, "unmoved");
    // A version table outside 0 … N blocks migrate_to but not set_version, which repairs it.
    exec(&db, "update schema_version set version = 99");
    assert!(matches!(
        m.migrate(),
        Err(MigrateError::BadVersion {
            whence: "database",
            ..
        })
    ));
    m.set_version(3).unwrap();
    let s = m.status().unwrap();
    assert_eq!((s.current, s.target, s.pending), (3, 3, 0));
}

#[test]
fn custom_version_table() {
    let db = mem_db();
    let migrations = load_migrations(&testdata("blog")).unwrap();
    let mut m = Migrator::new(
        &db,
        migrations,
        Options {
            version_table: Some("migration_state".to_string()),
            ..Options::default()
        },
    )
    .unwrap();
    m.migrate_to(1).unwrap();
    let names = table_names(&db);
    assert!(names.iter().any(|n| n == "migration_state"));
    assert!(!names.iter().any(|n| n == "schema_version"));
}

#[test]
fn invalid_version_table_name_is_rejected() {
    let db = mem_db();
    let migrations = load_migrations(&testdata("blog")).unwrap();
    assert!(
        Migrator::new(
            &db,
            migrations,
            Options {
                version_table: Some("bad name; drop table x".to_string()),
                ..Options::default()
            },
        )
        .is_err()
    );
}

// ───────────────────────────── target grammar ─────────────────────────────

#[test]
fn resolves_target_grammar() {
    const N: u32 = 5;
    assert_eq!(resolve_targets("", 0, N).unwrap(), vec![5]);
    assert_eq!(resolve_targets("last", 2, N).unwrap(), vec![5]);
    assert_eq!(resolve_targets("3", 0, N).unwrap(), vec![3]);
    assert_eq!(resolve_targets("0", 5, N).unwrap(), vec![0]);
    assert_eq!(resolve_targets("+2", 1, N).unwrap(), vec![3]);
    assert_eq!(resolve_targets("-2", 5, N).unwrap(), vec![3]);
    assert_eq!(resolve_targets("-+1", 5, N).unwrap(), vec![4, 5]);
    assert_eq!(resolve_targets("-+3", 5, N).unwrap(), vec![2, 5]);
    for bad in ["6", "-1", "+9", "-+9", "banana", "+"] {
        assert!(
            resolve_targets(bad, if bad == "-1" { 0 } else { 5 }, N).is_err(),
            "{bad}"
        );
    }
}

// ───────────────────────────── scaffolding ─────────────────────────────

#[test]
fn new_migration_scaffolds_next_sequence() {
    let dir = std::env::temp_dir().join(format!("jed_migrate_new_{}", std::process::id()));
    let _ = std::fs::remove_dir_all(&dir);

    let p1 = new_migration(&dir, "create_users").unwrap();
    assert_eq!(p1.file_name().unwrap(), "001_create_users.sql");
    let body = std::fs::read_to_string(&p1).unwrap();
    assert!(body.contains(jed_migrate::SEPARATOR));

    let p2 = new_migration(&dir, "add_posts").unwrap();
    assert_eq!(p2.file_name().unwrap(), "002_add_posts.sql");

    // The comment-only stubs have empty up halves, so loading them refuses the set.
    assert!(load_migrations(&dir).is_err());

    let _ = std::fs::remove_dir_all(&dir);
}

/// One recorded `on_start` call: (sequence, name, direction, sql).
type StartEvent = (u32, String, String, String);

/// Options whose `on_start` records every call into the returned shared log.
fn recording_options() -> (Options, Rc<RefCell<Vec<StartEvent>>>) {
    let events: Rc<RefCell<Vec<StartEvent>>> = Rc::default();
    let log = Rc::clone(&events);
    let opts = Options {
        on_start: Some(Box::new(move |seq, name, direction, sql| {
            log.borrow_mut()
                .push((seq, name.into(), direction.into(), sql.into()));
        })),
        ..Options::default()
    };
    (opts, events)
}

#[test]
fn on_start_reports_each_step() {
    let db = mem_db();
    let migrations = load_migrations(&testdata("blog")).unwrap();
    let (opts, events) = recording_options();
    let mut m = Migrator::new(&db, migrations, opts).unwrap();
    let mg = m.migrations().to_vec();
    let ev = |seq: u32, direction: &str, sql: &str| -> StartEvent {
        let name = mg[(seq - 1) as usize].name.clone();
        (seq, name, direction.into(), sql.into())
    };

    // Up 0 → 3: one call per step, in order, each with that migration's up half.
    m.migrate().unwrap();
    assert_eq!(
        *events.borrow(),
        [
            ev(1, "up", &mg[0].up),
            ev(2, "up", &mg[1].up),
            ev(3, "up", &mg[2].up)
        ]
    );

    // The already-at-target fast path and a refused target run no step, so no call.
    events.borrow_mut().clear();
    m.migrate().unwrap();
    assert!(matches!(
        m.migrate_to(4),
        Err(MigrateError::BadVersion { .. })
    ));
    m.set_version(3).unwrap();
    assert!(events.borrow().is_empty());

    // Down 3 → 1: each step reports the migration being reversed (its own sequence) and its
    // down half.
    m.migrate_to(1).unwrap();
    let down = |i: usize| mg[i].down.clone().unwrap();
    assert_eq!(
        *events.borrow(),
        [ev(3, "down", &down(2)), ev(2, "down", &down(1))]
    );
}

#[test]
fn on_start_skips_refused_irreversible_step_and_precedes_failure() {
    let db = mem_db();
    let migrations = load_migrations(&testdata("irreversible")).unwrap();
    let (opts, events) = recording_options();
    let mut m = Migrator::new(&db, migrations, opts).unwrap();
    m.migrate().unwrap();
    // The down through the irreversible 002 is refused before the step starts: no call.
    events.borrow_mut().clear();
    assert!(matches!(
        m.migrate_to(0),
        Err(MigrateError::Irreversible { .. })
    ));
    assert!(events.borrow().is_empty());

    // A step that then fails was already reported.
    let up = "insert into nope (id) values (1);".to_string();
    let bad = vec![jed_migrate::Migration {
        sequence: 1,
        name: "001_bad".to_string(),
        up: up.clone(),
        down: None,
    }];
    let (opts, events) = recording_options();
    let db = mem_db();
    let mut m = Migrator::new(&db, bad, opts).unwrap();
    assert!(matches!(m.migrate(), Err(MigrateError::Migration { .. })));
    assert_eq!(
        *events.borrow(),
        [(1, "001_bad".to_string(), "up".to_string(), up)]
    );
}

// ───────────────────────────── single-transaction mode ─────────────────────────────

/// `recording_options` with the single-transaction mode on (design.md §6.3).
fn single_tx_recording_options() -> (Options, Rc<RefCell<Vec<StartEvent>>>) {
    let (mut opts, events) = recording_options();
    opts.single_transaction = true;
    (opts, events)
}

fn single_tx_options() -> Options {
    Options {
        single_transaction: true,
        ..Options::default()
    }
}

#[test]
fn single_transaction_round_trips() {
    let db = mem_db();
    let migrations = load_migrations(&testdata("blog")).unwrap();
    let (opts, events) = single_tx_recording_options();
    let mut m = Migrator::new(&db, migrations, opts).unwrap();
    let mg = m.migrations().to_vec();
    let ev = |seq: u32, direction: &str, sql: &str| -> StartEvent {
        let name = mg[(seq - 1) as usize].name.clone();
        (seq, name, direction.into(), sql.into())
    };

    // Up 0 → 3 in one transaction: on_start still fires once per step, in walk order.
    m.migrate().unwrap();
    assert_eq!(m.current_version().unwrap(), 3);
    assert_eq!(table_names(&db), vec!["posts", "schema_version", "users"]);
    assert_eq!(
        *events.borrow(),
        [
            ev(1, "up", &mg[0].up),
            ev(2, "up", &mg[1].up),
            ev(3, "up", &mg[2].up)
        ]
    );

    // The fast path runs nothing.
    events.borrow_mut().clear();
    m.migrate().unwrap();
    assert!(events.borrow().is_empty());

    // Down 3 → 0 in one transaction: each step reports the migration it reverses.
    m.migrate_to(0).unwrap();
    assert_eq!(m.current_version().unwrap(), 0);
    assert_eq!(table_names(&db), vec!["schema_version"]);
    let down = |i: usize| mg[i].down.clone().unwrap();
    assert_eq!(
        *events.borrow(),
        [
            ev(3, "down", &down(2)),
            ev(2, "down", &down(1)),
            ev(1, "down", &down(0))
        ]
    );
}

#[test]
fn single_transaction_failure_rolls_back_the_whole_run() {
    // Per step, the failing 003 leaves the database at 2.
    let per_step_db = mem_db();
    let migrations = load_migrations(&testdata("all_or_nothing")).unwrap();
    let mut per_step = Migrator::new(&per_step_db, migrations.clone(), Options::default()).unwrap();
    assert!(matches!(
        per_step.migrate(),
        Err(MigrateError::Migration { .. })
    ));
    assert_eq!(per_step.current_version().unwrap(), 2);

    // In one transaction, the same failure leaves the database at 0, with neither table.
    let db = mem_db();
    let (opts, events) = single_tx_recording_options();
    let mut m = Migrator::new(&db, migrations, opts).unwrap();
    let err = m.migrate().expect_err("003 fails");
    match &err {
        MigrateError::Migration {
            name, direction, ..
        } => assert_eq!((name.as_str(), *direction), ("003_fill_parts", "up")),
        other => panic!("expected MigrateError::Migration, got {other:?}"),
    }
    assert_eq!(err.sql_state(), Some("42P01"));
    assert_eq!(m.current_version().unwrap(), 0, "the whole run rolled back");
    assert_eq!(table_names(&db), vec!["schema_version"]);
    // Every step that ran was reported; the last names the one that failed.
    let names: Vec<String> = events.borrow().iter().map(|e| e.1.clone()).collect();
    assert_eq!(
        names,
        ["001_create_gadgets", "002_create_parts", "003_fill_parts"]
    );
    // No transaction is left open: the migrator keeps working.
    m.migrate_to(2).unwrap();
    assert_eq!(m.current_version().unwrap(), 2);
}

#[test]
fn single_transaction_refuses_irreversible_up_front() {
    let migrations = load_migrations(&testdata("all_or_nothing")).unwrap();

    // Per step, the down walk 2 → 0 commits 002's down, then refuses 001.
    let per_step_db = mem_db();
    let mut per_step = Migrator::new(&per_step_db, migrations.clone(), Options::default()).unwrap();
    per_step.migrate_to(2).unwrap();
    assert!(matches!(
        per_step.migrate_to(0),
        Err(MigrateError::Irreversible { sequence: 1, .. })
    ));
    assert_eq!(per_step.current_version().unwrap(), 1);

    // In one transaction it is refused before anything runs: no step, no on_start call.
    let db = mem_db();
    let (opts, events) = single_tx_recording_options();
    let mut m = Migrator::new(&db, migrations, opts).unwrap();
    m.migrate_to(2).unwrap();
    events.borrow_mut().clear();
    match m.migrate_to(0) {
        Err(MigrateError::Irreversible { sequence, name }) => {
            assert_eq!((sequence, name.as_str()), (1, "001_create_gadgets"))
        }
        other => panic!("expected MigrateError::Irreversible, got {other:?}"),
    }
    assert!(events.borrow().is_empty());
    assert_eq!(m.current_version().unwrap(), 2, "version must be unmoved");
    assert_eq!(table_names(&db), vec!["gadgets", "parts", "schema_version"]);
    // A down walk that stops above the irreversible migration still runs.
    m.migrate_to(1).unwrap();
}

#[test]
fn single_transaction_panicking_on_start_rolls_back() {
    let db = mem_db();
    let migrations = load_migrations(&testdata("blog")).unwrap();
    let opts = Options {
        on_start: Some(Box::new(|seq, _, _, _| {
            if seq == 2 {
                panic!("boom");
            }
        })),
        ..single_tx_options()
    };
    let mut m = Migrator::new(&db, migrations, opts).unwrap();
    let result = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| m.migrate()));
    assert!(result.is_err(), "the callback's panic propagates");
    // Step 1 ran inside the run's transaction, so it rolled back with it.
    assert_eq!(m.current_version().unwrap(), 0);
    assert_eq!(table_names(&db), vec!["schema_version"]);
    // No transaction is left open: a run that stops short of step 2 commits.
    m.migrate_to(1).unwrap();
    assert_eq!(m.current_version().unwrap(), 1);
}
