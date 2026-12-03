//! Overflow-chain `page_read` accrual (spec/design/large-values.md §8.1/§12; cost.md §3
//! "page_read"). A scan's up-front page_read block counts the B-tree nodes the bound intersects
//! PLUS one per overflow chain page of every record the bound admits. The conformance corpus
//! cannot exercise this (its tables use the 8 KiB default page, where nothing spills), so these
//! tests pin the accrual at page_size 256 by comparing a spilling table against a control table
//! of identical shape (same schema, same keys, same row count, one leaf each) whose values stay
//! inline — the cost delta is exactly the chain pages. Mirrored in Go
//! (overflow_cost_test.go) and TS (tests/overflow_cost.test.ts).

use jed::{CreateOptions, Database, Outcome, Session, SessionOptions};

// page_size 256 ⇒ cap = 240, RECORD_MAX = 114. A 600-byte text payload spills into
// ceil(600/240) = 3 overflow pages; a 300-byte bytea into ceil(300/240) = 2. Payloads are
// incompressible filler so Slice B's compress pass rejects them (store-smaller) and they
// genuinely spill plain — compression's own costs are pinned in compressed_cost.rs.
const PAGE_SIZE: u32 = 256;
const TEXT_CHAIN_PAGES: i64 = 3;
const BYTEA_CHAIN_PAGES: i64 = 2;

/// Incompressible filler (spec/fileformat/format.md "Fixtures"): xorshift32("JEDB") mapped to a
/// 64-char alphabet (text) or hex bytes (bytea literals). High-entropy, so Slice B's compress
/// pass never wins store-smaller and the value genuinely spills PLAIN — keeping these tests
/// about overflow chains. Mirrors verify.rb's filler_text/filler_bytes.
const ALPHA64: &[u8] = b"ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";

fn filler_step(mut x: u32) -> u32 {
    x ^= x << 13;
    x ^= x >> 17;
    x ^ (x << 5)
}

fn filler_text(n: usize) -> String {
    let mut x: u32 = 0x4A45_4442;
    (0..n)
        .map(|_| {
            x = filler_step(x);
            ALPHA64[(x % 64) as usize] as char
        })
        .collect()
}

fn filler_bytes_hex(n: usize) -> String {
    let mut x: u32 = 0x4A45_4442;
    let mut out = String::with_capacity(n * 2);
    for _ in 0..n {
        x = filler_step(x);
        out.push_str(&format!("{:02x}", x % 256));
    }
    out
}

fn cost(db: &mut Session, sql: &str) -> i64 {
    match db.query_outcome(sql, &[]).unwrap() {
        Outcome::Query { cost, .. } => cost,
        Outcome::Statement { cost, .. } => cost,
    }
}

fn stream_cost(db: &mut Session, sql: &str) -> i64 {
    let mut rows = db.query(sql, &[]).unwrap();
    for r in &mut rows {
        r.unwrap();
    }
    rows.cost()
}

/// Two tables of identical shape: `spill` row 1 carries a 600-char text (3-page chain),
/// `control` keeps every value inline. Row 2 is inline in both.
fn two_tables() -> Session {
    let mut db = Database::create(CreateOptions {
        page_size: PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default());
    let big = filler_text(600);
    db.query_outcome("CREATE TABLE spill (id i32 PRIMARY KEY, body text)", &[])
        .unwrap();
    db.query_outcome(
        &format!("INSERT INTO spill VALUES (1, '{big}'), (2, 'small')"),
        &[],
    )
    .unwrap();
    db.query_outcome("CREATE TABLE control (id i32 PRIMARY KEY, body text)", &[])
        .unwrap();
    db.query_outcome("INSERT INTO control VALUES (1, 'tiny'), (2, 'small')", &[])
        .unwrap();
    db
}

#[test]
fn full_scan_charges_chain_pages() {
    let mut db = two_tables();
    let spill = cost(&mut db, "SELECT * FROM spill");
    let control = cost(&mut db, "SELECT * FROM control");
    // Identical plans, rows, and tree shape — the only difference is the 3-page chain.
    assert_eq!(spill, control + TEXT_CHAIN_PAGES);
}

/// An INSERT of rows `lo..=hi` into an (id, body text) table, each body the short inline 'f'.
fn inline_filler_rows(table: &str, lo: i64, hi: i64) -> String {
    let rows: Vec<String> = (lo..=hi).map(|i| format!("({i},'f')")).collect();
    format!("INSERT INTO {table} VALUES {}", rows.join(","))
}

#[test]
fn bounded_scan_charges_only_admitted_chains() {
    let mut db = two_tables();
    // Identical inline filler rows 3..30 in both tables, which no predicate below admits: each PK
    // point descent charges an index_fetch (32, cost.md §3), so on two rows a full scan would win
    // (and pay row 1's chain for every lookup). Both trees stay one leaf.
    db.query_outcome(&inline_filler_rows("spill", 3, 30), &[])
        .unwrap();
    db.query_outcome(&inline_filler_rows("control", 3, 30), &[])
        .unwrap();
    // The point lookup that admits the spilled record pays its chain ...
    let spill_hit = cost(&mut db, "SELECT * FROM spill WHERE id = 1");
    let control_hit = cost(&mut db, "SELECT * FROM control WHERE id = 1");
    assert_eq!(spill_hit, control_hit + TEXT_CHAIN_PAGES);
    assert_eq!(
        stream_cost(&mut db, "SELECT * FROM spill WHERE id = 1"),
        spill_hit
    );
    assert_eq!(
        stream_cost(&mut db, "SELECT * FROM control WHERE id = 1"),
        control_hit
    );
    // ... the one that admits only the inline record pays nothing extra.
    let spill_inline = cost(&mut db, "SELECT * FROM spill WHERE id = 2");
    let control_inline = cost(&mut db, "SELECT * FROM control WHERE id = 2");
    assert_eq!(spill_inline, control_inline);
}

#[test]
fn limit_does_not_lower_the_block() {
    // The spilled record is row 2, so LIMIT 1 emits only the inline row 1 — yet the page_read
    // block (which never short-circuits — cost.md §3 "LIMIT short-circuit") still counts the
    // bound's chain pages.
    let mut db = Database::create(CreateOptions {
        page_size: PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default());
    let big = filler_text(600);
    db.query_outcome("CREATE TABLE spill (id i32 PRIMARY KEY, body text)", &[])
        .unwrap();
    db.query_outcome(
        &format!("INSERT INTO spill VALUES (1, 'small'), (2, '{big}')"),
        &[],
    )
    .unwrap();
    db.query_outcome("CREATE TABLE control (id i32 PRIMARY KEY, body text)", &[])
        .unwrap();
    db.query_outcome("INSERT INTO control VALUES (1, 'small'), (2, 'tiny')", &[])
        .unwrap();
    let spill = cost(&mut db, "SELECT * FROM spill LIMIT 1");
    let control = cost(&mut db, "SELECT * FROM control LIMIT 1");
    assert_eq!(spill, control + TEXT_CHAIN_PAGES);
}

#[test]
fn mutation_scans_charge_only_touched_chains() {
    // A DELETE whose filter READS the spilled column pays its chain (the touched set —
    // cost.md §3); a bare DELETE reads no column, so dropping the rows charges nothing extra.
    let mut db = two_tables();
    let spill_touch = cost(&mut db, "DELETE FROM spill WHERE body = 'nope'");
    let control_touch = cost(&mut db, "DELETE FROM control WHERE body = 'nope'");
    assert_eq!(spill_touch, control_touch + TEXT_CHAIN_PAGES);
    let spill_bare = cost(&mut db, "DELETE FROM spill");
    let control_bare = cost(&mut db, "DELETE FROM control");
    assert_eq!(spill_bare, control_bare);
}

#[test]
fn untouched_columns_charge_nothing() {
    // The touched set (cost.md §3 "The touched set"): a query that never references the spilled
    // column pays neither its chain pages nor anything else for it — the large-values.md §7
    // headline case — while one that does still pays.
    let mut db = two_tables();
    // Projection-only touch ...
    let spill = cost(&mut db, "SELECT id FROM spill");
    let control = cost(&mut db, "SELECT id FROM control");
    assert_eq!(spill, control);
    // ... an aggregate touches only its argument (count(*) touches nothing) ...
    let spill_cnt = cost(&mut db, "SELECT count(*) FROM spill");
    let control_cnt = cost(&mut db, "SELECT count(*) FROM control");
    assert_eq!(spill_cnt, control_cnt);
    // ... a WHERE reference is a touch even when only `id` is projected ...
    let spill_w = cost(&mut db, "SELECT id FROM spill WHERE body = 'nope'");
    let control_w = cost(&mut db, "SELECT id FROM control WHERE body = 'nope'");
    assert_eq!(spill_w, control_w + TEXT_CHAIN_PAGES);
    // ... and an UPDATE that ASSIGNS the spilled column without reading it (a constant
    // source) skips its chain too — only assignment sources touch, not targets.
    let spill_u = cost(&mut db, "UPDATE spill SET body = 'tiny2' WHERE id = 2");
    let control_u = cost(&mut db, "UPDATE control SET body = 'tiny2' WHERE id = 2");
    assert_eq!(spill_u, control_u);
}

#[test]
fn multiple_chains_sum() {
    // One record with two externalized values charges the sum of both chains: 3 + 2 = 5.
    let mut db = Database::create(CreateOptions {
        page_size: PAGE_SIZE,
        ..Default::default()
    })
    .unwrap()
    .session(SessionOptions::default());
    let big_text = filler_text(600);
    let big_hex = filler_bytes_hex(300);
    db.query_outcome(
        "CREATE TABLE spill (id i32 PRIMARY KEY, body text, blob bytea)",
        &[],
    )
    .unwrap();
    db.query_outcome(
        &format!("INSERT INTO spill VALUES (1, '{big_text}', '\\x{big_hex}')"),
        &[],
    )
    .unwrap();
    db.query_outcome(
        "CREATE TABLE control (id i32 PRIMARY KEY, body text, blob bytea)",
        &[],
    )
    .unwrap();
    db.query_outcome("INSERT INTO control VALUES (1, 'tiny', '\\xcafe')", &[])
        .unwrap();
    let spill = cost(&mut db, "SELECT * FROM spill");
    let control = cost(&mut db, "SELECT * FROM control");
    assert_eq!(spill, control + TEXT_CHAIN_PAGES + BYTEA_CHAIN_PAGES);
}
