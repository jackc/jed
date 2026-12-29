//! Physical lazy (read-on-touch) materialization of large values
//! (spec/design/large-values.md §14, phase 2). A lazily-loaded record holds unfetched
//! references for its external/compressed values; the scan layer resolves exactly the
//! query's touched columns through the pager, the open-time reachability walk follows
//! chains by headers only, and a dirty leaf's re-encode resolves what it must at commit.
//! These tests pin all three physically: corrupting every overflow-chain *payload* on disk
//! is invisible to open and to untouching queries, and surfaces as `XX001` only when the
//! spilled column is touched. Mirrored in Go (lazy_large_values_test.go) and TS
//! (tests/lazy_large_values.test.ts).

use jed::{CreateOptions, Database, MemoryOptions, OpenOptions, Outcome, Session, SessionOptions};

pub(crate) const PAGE_SIZE: u32 = 256;

/// SQL results belong in foreign_key_*child.test. This physical check proves a reverse FK
/// scan never fetches an unrelated overflow payload, even when that payload is corrupt.
#[test]
fn reverse_foreign_key_leaves_unrelated_payloads_deferred() {
    let path = tmp("jed_lazy_fk.jed");
    let _ = std::fs::remove_file(&path);
    {
        let mut db = Database::create(
            &path,
            CreateOptions {
                page_size: PAGE_SIZE,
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
        db.query_outcome("CREATE TABLE p (id text PRIMARY KEY)", &[])
            .unwrap();
        db.query_outcome("INSERT INTO p VALUES ('keep'),('delete'),('update')", &[])
            .unwrap();
        seed(&mut db);
        db.query_outcome(
            "ALTER TABLE t ADD COLUMN pid text DEFAULT 'keep' REFERENCES p(id)",
            &[],
        )
        .unwrap();
    }
    corrupt_overflow_payloads(&path);
    let mut db = Database::open_with_options(
        &path,
        OpenOptions {
            skip_fsync: true,
            ..Default::default()
        },
    )
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    db.query_outcome("DELETE FROM p WHERE id='delete'", &[])
        .unwrap();
    db.query_outcome("UPDATE p SET id='updated' WHERE id='update'", &[])
        .unwrap();
    assert_eq!(
        db.query_outcome("DELETE FROM p WHERE id='keep'", &[])
            .unwrap_err()
            .code(),
        "23503"
    );
    assert_eq!(
        db.query_outcome("SELECT body FROM t WHERE id=1", &[])
            .unwrap_err()
            .code(),
        "XX001"
    );
    drop(db);
    remove_db(&path);
}

/// Incompressible filler (spec/fileformat/format.md "Fixtures") — see overflow_cost.rs.
const ALPHA64: &[u8] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";

fn filler_text(n: usize) -> String {
    let mut x: u32 = 0x4A45_4442;
    (0..n)
        .map(|_| {
            x ^= x << 13;
            x ^= x >> 17;
            x ^= x << 5;
            ALPHA64[(x % 64) as usize] as char
        })
        .collect()
}

pub(crate) fn tmp(name: &str) -> std::path::PathBuf {
    std::env::temp_dir().join(format!("{}-{name}", std::process::id()))
}

/// Remove a closed test database and the `<path>.lock/` coordination bundle opening it created
/// beside it (spec/design/locking.md).
pub(crate) fn remove_db(path: &std::path::Path) {
    let _ = std::fs::remove_file(path);
    let _ = std::fs::remove_dir_all(path.with_extension("jed.lock"));
}

fn cost(db: &mut Session, sql: &str) -> i64 {
    match db.query_outcome(sql, &[]).unwrap() {
        Outcome::Query { cost, .. } => cost,
        Outcome::Statement { cost, .. } => cost,
    }
}

fn query_rows(db: &mut Session, sql: &str) -> Vec<Vec<jed::Value>> {
    match db.query_outcome(sql, &[]).unwrap() {
        Outcome::Query { rows, .. } => rows,
        _ => panic!("expected a query result"),
    }
}

/// One row per stored form at ps=256 (RECORD_MAX 114, cap 240): id 1 external-plain
/// (incompressible 600-char filler → a 3-page chain), id 2 external-compressed (half
/// filler / half run → the ~212-byte block spills to a 1-page chain), id 3
/// inline-compressed (a 600-char run), id 4 plain inline.
pub(crate) fn seed(db: &mut Session) {
    db.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY, body text)", &[])
        .unwrap();
    let plain = filler_text(600);
    let extc = format!("{}{}", filler_text(200), "y".repeat(200));
    let inlc = "x".repeat(600);
    db.query_outcome(
        &format!("INSERT INTO t VALUES (1, '{plain}'), (2, '{extc}'), (3, '{inlc}'), (4, 'tiny')"),
        &[],
    )
    .unwrap();
}

/// The v7 per-page checksum (spec/fileformat/format.md *Page header*) — replicated here (like
/// `filler_text`) so the corruption below can stay checksum-**valid**: CRC-32/IEEE over the page
/// minus its own 4-byte field at `[12, 16)`.
fn page_crc(page: &[u8]) -> u32 {
    let mut crc: u32 = 0xFFFF_FFFF;
    for &b in page[0..12].iter().chain(&page[16..]) {
        crc ^= b as u32;
        for _ in 0..8 {
            let mask = (crc & 1).wrapping_neg();
            crc = (crc >> 1) ^ (0xEDB8_8320 & mask);
        }
    }
    !crc
}

/// Overwrite every overflow page's **payload** (offset 16+, v7) with 0xFF, keeping the 16-byte
/// header (page_type / item_count / next_page) intact — so the header-only chain walk still works
/// — then **recompute the v7 per-page CRC** so the page stays checksum-valid. This isolates the
/// decode-time failure (non-UTF-8 for a plain text payload, a malformed LZ4 block for a compressed
/// one) from the per-page checksum: a checksum-*inconsistent* corruption is instead caught at open
/// (the dedicated test in checksum.rs). Any read of the chain's bytes still yields garbage.
pub(crate) fn corrupt_overflow_payloads(path: &std::path::Path) {
    // A checkpoint has no incremental dirty-page descriptor: isolate inherited lazy decoding.
    let db = Database::open_with_options(
        path,
        OpenOptions {
            skip_fsync: true,
            ..Default::default()
        },
    )
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    let mut bytes = db.to_image(PAGE_SIZE, db.txid()).unwrap();
    drop(db);
    let ps = PAGE_SIZE as usize;
    let pages = bytes.len() / ps;
    let mut corrupted = 0;
    for i in 2..pages {
        if bytes[i * ps] == 4 {
            for b in &mut bytes[i * ps + 16..(i + 1) * ps] {
                *b = 0xFF;
            }
            let crc = page_crc(&bytes[i * ps..(i + 1) * ps]);
            bytes[i * ps + 12..i * ps + 16].copy_from_slice(&crc.to_be_bytes());
            corrupted += 1;
        }
    }
    assert!(corrupted >= 4, "expected several overflow pages to corrupt");
    std::fs::write(path, &bytes).unwrap();
}

/// The core phase-2 pin: with every chain payload corrupted, open succeeds (the
/// reachability walk reads headers only), untouching queries succeed (no chain read, no
/// decompression), and touching the spilled column fails `XX001` — read-on-touch, physically.
#[test]
fn chains_are_read_only_when_touched() {
    let path = tmp("jed_lazy_touch.jed");
    let _ = std::fs::remove_file(&path);
    {
        let mut db = Database::create(
            &path,
            CreateOptions {
                page_size: PAGE_SIZE,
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
        seed(&mut db);
        drop(db);
    }
    corrupt_overflow_payloads(&path);

    // Open walks live chains by headers only — corrupt payloads are invisible.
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

    // Untouching queries never read a chain or decompress a block.
    let ids = query_rows(&mut db, "SELECT id FROM t");
    assert_eq!(ids.len(), 4);
    let count = query_rows(&mut db, "SELECT count(*) FROM t");
    assert_eq!(count[0][0].render(), "4");

    // Touching the spilled column reads the chain: the corruption surfaces as XX001 —
    // non-UTF-8 for the external-plain text, a malformed LZ4 block for external-compressed.
    for id in [1, 2] {
        let err = db
            .query_outcome(&format!("SELECT body FROM t WHERE id = {id}"), &[])
            .expect_err("a corrupted chain must fail when touched");
        assert_eq!(err.code(), "XX001", "id {id}");
    }

    // The inline-compressed and plain rows live in the (uncorrupted) leaf: still exact.
    let r3 = query_rows(&mut db, "SELECT body FROM t WHERE id = 3");
    assert_eq!(r3[0][0].render(), "x".repeat(600));
    let r4 = query_rows(&mut db, "SELECT body FROM t WHERE id = 4");
    assert_eq!(r4[0][0].render(), "tiny");

    drop(db);
    remove_db(&path);
}

/// All three lazy forms materialize exactly through the paged path (resolution correctness).
#[test]
fn lazy_values_round_trip_exactly() {
    let path = tmp("jed_lazy_roundtrip.jed");
    let _ = std::fs::remove_file(&path);
    {
        let mut db = Database::create(
            &path,
            CreateOptions {
                page_size: PAGE_SIZE,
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
        seed(&mut db);
        drop(db);
    }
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
    let rows = query_rows(&mut db, "SELECT body FROM t");
    let got: Vec<String> = rows.iter().map(|r| r[0].render()).collect();
    assert_eq!(
        got,
        vec![
            filler_text(600),
            format!("{}{}", filler_text(200), "y".repeat(200)),
            "x".repeat(600),
            "tiny".to_string(),
        ]
    );
    drop(db);
    remove_db(&path);
}

/// An UPDATE that never touches the spilled column re-stores it without losing it: the
/// rewritten row and the dirty leaf's other rows keep the value's stored form and chain, and a
/// reopen reads everything back exactly (large-values.md §15; chain_sharing.rs pins the sharing).
#[test]
fn update_of_other_columns_preserves_spilled_values() {
    let path = tmp("jed_lazy_update.jed");
    let _ = std::fs::remove_file(&path);
    let big = filler_text(600);
    {
        let mut db = Database::create(
            &path,
            CreateOptions {
                page_size: PAGE_SIZE,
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
        db.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY, body text, n i32)", &[])
            .unwrap();
        db.query_outcome(
            &format!("INSERT INTO t VALUES (1, '{big}', 10), (2, 'small', 20)"),
            &[],
        )
        .unwrap();
        drop(db);
    }
    {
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
        // Dirties the leaf carrying row 1's unfetched body without touching it: row 1 keeps its
        // stored form and chain at commit.
        db.query_outcome("UPDATE t SET n = 99 WHERE id = 2", &[])
            .unwrap();
        // Rewrites row 1 itself: the unassigned body is carried over with its chain.
        db.query_outcome("UPDATE t SET n = 11 WHERE id = 1", &[])
            .unwrap();
        drop(db);
    }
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
    let rows = query_rows(&mut db, "SELECT body, n FROM t");
    assert_eq!(rows[0][0].render(), big);
    assert_eq!(rows[0][1].render(), "11");
    assert_eq!(rows[1][0].render(), "small");
    assert_eq!(rows[1][1].render(), "99");
    drop(db);
    remove_db(&path);
}

/// Logical cost is mode-independent (cost.md §3): a demand-paged file and a fully-resident
/// in-memory database charge identical costs for the same queries — the unfetched-reference
/// units equal the resident disposition plan's by construction.
#[test]
fn paged_and_resident_costs_match() {
    let path = tmp("jed_lazy_cost.jed");
    let _ = std::fs::remove_file(&path);
    let mut mem = Database::create_memory(MemoryOptions {
        page_size: PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    seed(&mut mem);
    {
        let mut db = Database::create(
            &path,
            CreateOptions {
                page_size: PAGE_SIZE,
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
        seed(&mut db);
        drop(db);
    }
    let mut paged = Database::open_with_options(
        &path,
        OpenOptions {
            skip_fsync: true,
            ..OpenOptions::default()
        },
    )
    .unwrap()
    .session(SessionOptions::default())
    .unwrap();
    for sql in [
        "SELECT * FROM t",
        "SELECT id FROM t",
        "SELECT count(*) FROM t",
        "SELECT min(body) FROM t",
        "SELECT body FROM t WHERE id = 1",
        "SELECT body FROM t WHERE id = 4",
        "SELECT id FROM t WHERE body = 'tiny'",
    ] {
        assert_eq!(cost(&mut mem, sql), cost(&mut paged, sql), "{sql}");
    }
    drop(paged);
    remove_db(&path);
}
