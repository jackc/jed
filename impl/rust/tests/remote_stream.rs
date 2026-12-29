//! The page service's stream transport (spec/pageservice/README.md §5.3): `Database::open_remote`
//! over a transport command and `Database::serve_page_stream` (`jed pages`) on the other end. These
//! are host-API tests (CLAUDE.md §10). The transport here is an in-process `serve_page_stream` over
//! OS pipes, which is what `ssh host jed pages /path` runs on the far side; the real-process corpus
//! (`service_stream.process.toml`) and the CLI's e2e tests run it as a separate process. No test
//! reaches a remote host.
#![cfg(unix)]

use std::path::{Path, PathBuf};

use jed::value::Value;
use jed::{BackupForm, CreateOptions, Credential, Database, OpenOptions};

fn tmp(name: &str) -> PathBuf {
    let dir = PathBuf::from(env!("CARGO_TARGET_TMPDIR")).join("remote_stream");
    std::fs::create_dir_all(&dir).unwrap();
    let path = dir.join(name);
    let _ = std::fs::remove_file(&path);
    let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));
    path
}

fn create(path: &Path) {
    let db = Database::create(path, CreateOptions::default()).unwrap();
    db.execute("CREATE TABLE t (id i64 PRIMARY KEY, v text)", &[])
        .unwrap();
    db.execute(
        "INSERT INTO t SELECT g, lpad(g::text, 200, 'x') FROM generate_series(1, 2000) g",
        &[],
    )
    .unwrap();
    db.close().unwrap();
}

fn open_remote(serve: &str, path: &Path) -> jed::Result<Database> {
    Database::open_remote_in_process(
        path,
        serve == "pages-read-only",
        &format!("remote:{}", path.display()),
        OpenOptions::default(),
    )
}

/// Open `path` locally once the in-process server of a closed remote handle has closed its own
/// handle (the far side of a real transport is another process, which exits instead).
fn open_after_server_exits(path: &Path) -> Database {
    let deadline = std::time::Instant::now() + std::time::Duration::from_secs(10);
    loop {
        match Database::open(path) {
            Ok(db) => return db,
            Err(e) if e.code() == "55006" && std::time::Instant::now() < deadline => {
                std::thread::sleep(std::time::Duration::from_millis(20));
            }
            Err(e) => panic!("open after the remote handle closed: {e:?}"),
        }
    }
}

fn scalar(db: &mut Database, sql: &str) -> i64 {
    let rows: Vec<_> = db
        .query(sql, &[])
        .unwrap()
        .collect::<Result<_, _>>()
        .unwrap();
    match &rows[0][0] {
        Value::Int(n) => *n,
        other => panic!("expected an i64, got {other:?}"),
    }
}

/// With no owner, `jed pages` becomes the owner and serves the stream; the remote client reads,
/// writes, and its commits land in the file.
#[test]
fn remote_client_through_a_transport_that_owns() {
    let path = tmp("owns.jed");
    create(&path);
    let mut remote = open_remote("pages", &path).unwrap();
    assert_eq!(remote.page_service_role_for_testing(), "client");
    assert_eq!(scalar(&mut remote, "SELECT count(*) FROM t"), 2000);
    assert_eq!(
        scalar(&mut remote, "SELECT sum(id)::i64 FROM t WHERE id > 1990"),
        19955
    );
    remote
        .execute("INSERT INTO t VALUES (5000, 'remote')", &[])
        .unwrap();
    remote.close().unwrap();

    let mut local = open_after_server_exits(&path);
    assert_eq!(scalar(&mut local, "SELECT count(*) FROM t"), 2001);
    local.close().unwrap();
}

/// With a live owner (this process), `jed pages` relays the stream to its endpoint: both sides see
/// each other's commits.
#[test]
fn remote_client_relayed_to_a_live_owner() {
    let path = tmp("relay.jed");
    create(&path);
    let mut owner = Database::open(&path).unwrap();
    assert_eq!(owner.page_service_role_for_testing(), "owner");
    let mut remote = open_remote("pages", &path).unwrap();
    remote
        .execute("INSERT INTO t VALUES (6000, 'from remote')", &[])
        .unwrap();
    assert_eq!(scalar(&mut owner, "SELECT count(*) FROM t"), 2001);
    owner
        .execute("DELETE FROM t WHERE id <= 1000", &[])
        .unwrap();
    assert_eq!(scalar(&mut remote, "SELECT count(*) FROM t"), 1001);

    // The owner leaves: the remote client's next transaction runs the transport again, which now
    // finds no owner and owns the file itself.
    owner.close().unwrap();
    assert_eq!(scalar(&mut remote, "SELECT count(*) FROM t"), 1001);
    remote
        .execute("INSERT INTO t VALUES (6001, 'after handoff')", &[])
        .unwrap();
    remote.close().unwrap();

    let mut local = open_after_server_exits(&path);
    assert_eq!(scalar(&mut local, "SELECT count(*) FROM t"), 1002);
    local.close().unwrap();
}

/// `jed pages --read-only` makes the connection read-only whatever the client asks.
#[test]
fn read_only_transport_refuses_writes() {
    let path = tmp("read_only.jed");
    create(&path);
    let mut remote = open_remote("pages-read-only", &path).unwrap();
    assert!(remote.read_only());
    assert_eq!(scalar(&mut remote, "SELECT count(*) FROM t"), 2000);
    let error = remote
        .execute("INSERT INTO t VALUES (7000, 'nope')", &[])
        .unwrap_err();
    assert_eq!(error.code(), "25006");
    remote.close().unwrap();
}

const KEY: [u8; 32] = [0x5a; 32];

fn create_encrypted(path: &Path) {
    let db = Database::create(
        path,
        CreateOptions {
            open: OpenOptions {
                credential: Some(Credential::Key(KEY)),
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .unwrap();
    db.execute("CREATE TABLE t (id i64 PRIMARY KEY, v text)", &[])
        .unwrap();
    db.execute(
        "INSERT INTO t SELECT g, lpad(g::text, 200, 'x') FROM generate_series(1, 2000) g",
        &[],
    )
    .unwrap();
    db.close().unwrap();
}

fn open_remote_with(path: &Path, credential: Option<Credential>) -> jed::Result<Database> {
    Database::open_remote_in_process(
        path,
        false,
        &format!("remote:{}", path.display()),
        OpenOptions {
            credential,
            ..OpenOptions::default()
        },
    )
}

fn open_with(path: &Path, credential: Option<Credential>) -> jed::Result<Database> {
    Database::open_with_options(
        path,
        OpenOptions {
            credential,
            ..OpenOptions::default()
        },
    )
}

/// The client's credential travels in `hello` (README.md §3.1): a `jed pages` with no owner to relay
/// to opens the encrypted database with it, and the client's commits land in the file.
#[test]
fn transport_owns_an_encrypted_database_with_the_hello_credential() {
    let path = tmp("encrypted_owns.jed");
    create_encrypted(&path);
    let mut remote = open_remote_with(&path, Some(Credential::Key(KEY))).unwrap();
    assert_eq!(remote.page_service_role_for_testing(), "client");
    assert_eq!(scalar(&mut remote, "SELECT count(*) FROM t"), 2000);
    remote
        .execute("INSERT INTO t VALUES (5000, 'remote')", &[])
        .unwrap();
    remote.close().unwrap();

    let deadline = std::time::Instant::now() + std::time::Duration::from_secs(10);
    let mut local = loop {
        match open_with(&path, Some(Credential::Key(KEY))) {
            Ok(db) => break db,
            Err(e) if e.code() == "55006" && std::time::Instant::now() < deadline => {
                std::thread::sleep(std::time::Duration::from_millis(20));
            }
            Err(e) => panic!("open after the remote handle closed: {e:?}"),
        }
    };
    assert_eq!(scalar(&mut local, "SELECT count(*) FROM t"), 2001);
    local.close().unwrap();
}

/// A `jed pages` that must own fails the open with the credential error the client's `hello`
/// earns: none for an encrypted database is `28P02`, a wrong one `28P01`, and one for a plaintext
/// database `28P03`.
#[test]
fn transport_reports_the_hello_credential_errors() {
    let path = tmp("encrypted_errors.jed");
    create_encrypted(&path);
    let code = |r: jed::Result<Database>| match r {
        Ok(_) => panic!("the remote open succeeded"),
        Err(e) => e.code().to_string(),
    };
    assert_eq!(code(open_remote_with(&path, None)), "28P02");
    assert_eq!(
        code(open_remote_with(&path, Some(Credential::Key([1; 32])))),
        "28P01"
    );
    let plain = tmp("plain_with_credential.jed");
    create(&plain);
    assert_eq!(
        code(open_remote_with(&plain, Some(Credential::Key(KEY)))),
        "28P03"
    );
}

/// A relaying `jed pages` takes the credential out of the `hello` (an owner's endpoint refuses one
/// with `08P01`), and the client sends it again on every connection: when the owner leaves, the
/// fresh transport the re-election runs owns the database with it.
#[test]
fn relayed_hello_drops_the_credential_and_a_reconnect_resends_it() {
    let path = tmp("encrypted_relay.jed");
    create_encrypted(&path);
    let mut owner = open_with(&path, Some(Credential::Key(KEY))).unwrap();
    assert_eq!(owner.page_service_role_for_testing(), "owner");
    let mut remote = open_remote_with(&path, Some(Credential::Key(KEY))).unwrap();
    remote
        .execute("INSERT INTO t VALUES (6000, 'from remote')", &[])
        .unwrap();
    assert_eq!(scalar(&mut owner, "SELECT count(*) FROM t"), 2001);

    owner.close().unwrap();
    assert_eq!(scalar(&mut remote, "SELECT count(*) FROM t"), 2001);
    remote
        .execute("INSERT INTO t VALUES (6001, 'after handoff')", &[])
        .unwrap();
    assert_eq!(scalar(&mut remote, "SELECT count(*) FROM t"), 2002);
    remote.close().unwrap();
}

/// The owner answers a read of page 2 or 3 with the key-block copy it holds, never the bytes at
/// those pages (spec/pageservice/README.md §3.3, spec/fileformat/encrypted.md §5, §14): with a copy
/// altered at rest under the running owner, a client still unlocks, and its backups carry the held
/// copy in both forms.
#[test]
fn the_owner_serves_its_held_key_block_not_the_stored_pages() {
    use std::io::{Seek, SeekFrom, Write};

    let path = tmp("encrypted_planted.jed");
    create_encrypted(&path);
    let ps = jed::DEFAULT_PAGE_SIZE as usize;
    let key_pages = |path: &Path| {
        let bytes = std::fs::read(path).unwrap();
        (
            bytes[2 * ps..3 * ps].to_vec(),
            bytes[3 * ps..4 * ps].to_vec(),
        )
    };
    let mut owner = open_with(&path, Some(Credential::Key(KEY))).unwrap();
    assert_eq!(owner.page_service_role_for_testing(), "owner");
    let (held, _) = key_pages(&path);
    // The genuine block at the next generation with its CRC-32/IEEE recomputed: selection prefers
    // it and no credential unwraps it.
    let mut planted = held.clone();
    let generation = u64::from_be_bytes(planted[8..16].try_into().unwrap());
    planted[8..16].copy_from_slice(&(generation + 1).to_be_bytes());
    let mut crc = 0xFFFF_FFFFu32;
    for &b in &planted[..124] {
        crc ^= b as u32;
        for _ in 0..8 {
            crc = if crc & 1 != 0 {
                (crc >> 1) ^ 0xEDB8_8320
            } else {
                crc >> 1
            };
        }
    }
    planted[124..128].copy_from_slice(&(!crc).to_be_bytes());
    {
        let mut file = std::fs::OpenOptions::new().write(true).open(&path).unwrap();
        for page in [2usize, 3] {
            file.seek(SeekFrom::Start((page * ps) as u64)).unwrap();
            file.write_all(&planted).unwrap();
        }
    }
    let (page2, page3) = key_pages(&path);
    assert!(page2 == planted && page3 == planted, "the copy is planted");

    // The stored pages would fail the unlock with 28P01.
    let mut remote = open_remote_with(&path, Some(Credential::Key(KEY))).unwrap();
    assert_eq!(remote.page_service_role_for_testing(), "client");
    assert_eq!(scalar(&mut remote, "SELECT count(*) FROM t"), 2000);
    for (form, backup_form) in [
        ("identical", BackupForm::PageIdentical),
        ("compacted", BackupForm::Compacted),
    ] {
        let dest = path.with_extension(format!("planted.{form}.jed"));
        let _ = std::fs::remove_file(&dest);
        remote.backup(&dest, backup_form).unwrap();
        let (page2, page3) = key_pages(&dest);
        assert!(
            page2 == held && page3 == held,
            "{form}: the client's copy does not carry the owner's held key block"
        );
        let mut copy = open_with(&dest, Some(Credential::Key(KEY))).unwrap();
        assert_eq!(scalar(&mut copy, "SELECT count(*) FROM t"), 2000, "{form}");
        copy.close().unwrap();
    }
    remote.close().unwrap();
    assert_eq!(scalar(&mut owner, "SELECT count(*) FROM t"), 2000);
    owner.close().unwrap();
}

/// An error the serving side reports at open is the open's error.
#[test]
fn missing_remote_file_is_the_open_error() {
    let path = tmp("missing.jed");
    let Err(error) = open_remote("pages", &path) else {
        panic!("opening a missing remote file succeeded");
    };
    assert_eq!(error.code(), "58P01");
}

/// A transport that cannot connect fails the open `08006` with its standard error.
#[test]
fn failing_transport_reports_its_stderr() {
    let Err(error) = Database::open_remote(
        vec![
            "sh".to_string(),
            "-c".to_string(),
            "echo 'ssh: connect to host nowhere: Connection refused' >&2; exit 255".to_string(),
        ],
        "remote:nowhere",
        OpenOptions {
            file_lock_timeout: std::time::Duration::from_millis(300),
            ..OpenOptions::default()
        },
    ) else {
        panic!("a failing transport opened");
    };
    assert_eq!(error.code(), "08006");
    assert!(
        error.message().contains("Connection refused"),
        "message: {}",
        error.message()
    );
}

/// `read_pages` requests this thread has sent.
fn read_requests() -> u64 {
    jed::pageservice::client::READ_PAGES_SENT.with(|sent| sent.get())
}

/// Scans over the stream transport read ahead: a full scan fetches its leaves in batches, a scan
/// stopped by LIMIT fetches no leaf beyond the first, and the cost is the local run's.
#[test]
fn scans_read_ahead_without_changing_cost() {
    let path = tmp("read_ahead.jed");
    create(&path);
    let full = "SELECT sum(length(v))::i64 FROM t";
    let first = "SELECT id FROM t ORDER BY id LIMIT 1";
    let (full_cost, first_cost) = {
        let local = Database::open(&path).unwrap();
        let mut rows = local.query(full, &[]).unwrap();
        rows.by_ref().for_each(drop);
        let full_cost = rows.cost();
        let mut rows = local.query(first, &[]).unwrap();
        rows.by_ref().for_each(drop);
        let first_cost = rows.cost();
        local.close().unwrap();
        (full_cost, first_cost)
    };

    let remote = open_remote("pages", &path).unwrap();
    let before = read_requests();
    let mut rows = remote.query(first, &[]).unwrap();
    rows.by_ref().for_each(drop);
    assert_eq!(rows.cost(), first_cost);
    drop(rows);
    assert_eq!(read_requests() - before, 1, "LIMIT 1 fetches one leaf");

    let before = read_requests();
    let mut rows = remote.query(full, &[]).unwrap();
    let total: Vec<_> = rows.by_ref().collect::<Result<_, _>>().unwrap();
    assert_eq!(rows.cost(), full_cost);
    drop(rows);
    assert_eq!(total[0][0], Value::Int(2000 * 200));
    let leaves = 2000 * 200 / 4096;
    let requests = read_requests() - before;
    assert!(
        requests * 4 < leaves,
        "{requests} read_pages requests for about {leaves} leaves"
    );
    remote.close().unwrap();
}

/// Take a page-identical and a compacted backup of `db` beside `path` under `tag`, and return their
/// bytes.
fn backups(db: &Database, path: &Path, tag: &str) -> (Vec<u8>, Vec<u8>) {
    let identical = path.with_extension(format!("{tag}.identical.jed"));
    let compacted = path.with_extension(format!("{tag}.compacted.jed"));
    let _ = std::fs::remove_file(&identical);
    let _ = std::fs::remove_file(&compacted);
    db.backup(&identical, BackupForm::PageIdentical).unwrap();
    db.backup(&compacted, BackupForm::Compacted).unwrap();
    (
        std::fs::read(&identical).unwrap(),
        std::fs::read(&compacted).unwrap(),
    )
}

/// A backup (page-service.md §9) through a stream client walks the same pinned version with
/// `read_pages`, so both forms are byte-identical to the local handle's backup — whether `jed pages`
/// relays to a live owner or owns the file itself.
#[test]
fn remote_backup_matches_the_local_backup() {
    let path = tmp("backup.jed");
    create(&path);
    {
        // Dead pages, so the free-list chain and the zeroed pages are exercised too.
        let db = Database::open(&path).unwrap();
        db.execute("DELETE FROM t WHERE id % 3 = 0", &[]).unwrap();
        db.execute("UPDATE t SET v = 'short' WHERE id < 500", &[])
            .unwrap();
        db.close().unwrap();
    }

    // Relayed: the local owner and the remote client back up the same committed version.
    let owner = Database::open(&path).unwrap();
    assert_eq!(owner.page_service_role_for_testing(), "owner");
    let local = backups(&owner, &path, "local");
    let remote = open_remote("pages", &path).unwrap();
    assert_eq!(remote.page_service_role_for_testing(), "client");
    let relayed = backups(&remote, &path, "relayed");
    assert!(
        local.0 == relayed.0,
        "relayed page-identical backup differs"
    );
    assert!(local.1 == relayed.1, "relayed compacted backup differs");
    remote.close().unwrap();
    owner.close().unwrap();

    // `jed pages` owns the file: nothing has committed since, so the backups are the same bytes.
    let remote = open_remote("pages", &path).unwrap();
    let owned = backups(&remote, &path, "owned");
    assert!(local.0 == owned.0, "owned page-identical backup differs");
    assert!(local.1 == owned.1, "owned compacted backup differs");
    remote.close().unwrap();

    let mut copy = open_after_server_exits(&path.with_extension("relayed.identical.jed"));
    assert_eq!(scalar(&mut copy, "SELECT count(*) FROM t"), 2000 - 666);
    copy.close().unwrap();
}
