//! The catalog tree (format.rs `catalog_tree`; spec/fileformat/format.md *Catalog*). These cover what
//! the corpus cannot express and the simulator's small catalogs may not reach: which pages a commit
//! writes for the catalog, the deferral and migration steps, and a from-scratch image's catalog.
//! Mirrors impl/go/catalog_tree_test.go.
use super::*;
use crate::pmap::{Child, Node};
use std::path::{Path, PathBuf};

const PAGE: u32 = 4096;

/// A path under Cargo's per-test temp dir (never the repo tree), cleared of any earlier run.
fn tmp(name: &str) -> PathBuf {
    let path = PathBuf::from(env!("CARGO_TARGET_TMPDIR")).join(name);
    for suffix in ["", ".jedtmp"] {
        let mut p = path.as_os_str().to_os_string();
        p.push(suffix);
        let _ = std::fs::remove_file(PathBuf::from(p));
    }
    let mut lock = path.as_os_str().to_os_string();
    lock.push(".lock");
    let _ = std::fs::remove_dir_all(PathBuf::from(lock));
    path
}

fn open(path: &Path) -> Database {
    Database::open_with_options(
        path,
        OpenOptions {
            skip_fsync: true,
            ..Default::default()
        },
    )
    .expect("open file db")
}

fn committed(db: &Database) -> Arc<Snapshot> {
    Arc::clone(&db.0.roots.read().unwrap().committed)
}

/// The page of the committed catalog tree's root.
fn cat_root_page(db: &Database) -> u32 {
    committed(db)
        .cat_store()
        .and_then(|st| st.tree_root().map(|r| r.page_ref().page))
        .unwrap_or(0)
}

/// The pages of the committed catalog tree's interior nodes, and its node count.
fn cat_tree_interiors(db: &Database) -> (HashSet<u32>, usize) {
    fn walk(n: &Node, out: &mut HashSet<u32>, nodes: &mut usize) {
        *nodes += 1;
        if n.children.is_empty() {
            return;
        }
        out.insert(n.page_ref().page);
        for c in &n.children {
            match c {
                Child::OnDisk(_) => *nodes += 1,
                Child::Resident(c) => walk(c, out, nodes),
            }
        }
    }
    let mut out = HashSet::new();
    let mut nodes = 0;
    if let Some(root) = committed(db).cat_store().and_then(|st| st.tree_root()) {
        walk(root, &mut out, &mut nodes);
    }
    (out, nodes)
}

fn assert_clean(db: &Database, when: &str) {
    let report = db
        .integrity_check(
            "main",
            &crate::IntegrityCheckOptions {
                constraints: true,
                ..Default::default()
            },
        )
        .unwrap_or_else(|e| panic!("{when}: integrity check: {}", e.message()));
    assert!(report.findings.is_empty(), "{when}: {:#?}", report.findings);
}

fn exec(s: &mut Session, sql: &str) {
    s.execute(sql, &[])
        .unwrap_or_else(|e| panic!("{:.80}: {}", sql, e.message()));
}

/// A catalog of several levels, with a body on an overflow chain: its interiors keep their page
/// while state entries change under them, a catalog page at the top of the file moves so the file
/// can shorten, and the file reopens to the same catalog.
#[test]
fn catalog_tree_defers_and_migrates() {
    let path = tmp("catalog-tree.jed");
    let db = Database::create(
        &path,
        CreateOptions {
            page_size: PAGE,
            open: OpenOptions {
                skip_fsync: true,
                ..Default::default()
            },
            ..Default::default()
        },
    )
    .expect("create file db");
    let mut s = db.session(SessionOptions::default()).unwrap();
    for i in 0..60 {
        exec(
            &mut s,
            &format!("CREATE TABLE w{i:02} (id i64 PRIMARY KEY, a text, b i64, c text)"),
        );
        exec(
            &mut s,
            &format!(
                "INSERT INTO w{i:02} SELECT g, 'v' || g, g % 13, lpad(g::text, 20, 'q') \
                 FROM generate_series(1, 300) g"
            ),
        );
        exec(&mut s, &format!("ANALYZE w{i:02}"));
    }
    // A view definition longer than a page: its body goes to an overflow chain.
    let literals: Vec<String> = (0..900).map(|i| format!("'literal-{i:04}'")).collect();
    exec(
        &mut s,
        &format!(
            "CREATE VIEW longv AS SELECT id FROM w00 WHERE a IN ({})",
            literals.join(", ")
        ),
    );
    exec(&mut s, "CREATE SEQUENCE sq");
    exec(
        &mut s,
        "CREATE TABLE t (id i64 PRIMARY KEY, pad text, n i64)",
    );
    exec(
        &mut s,
        "INSERT INTO t SELECT g, lpad(g::text, 300, 'x'), g % 7 FROM generate_series(1, 2000) g",
    );
    exec(&mut s, "CREATE TABLE small (id i64 PRIMARY KEY, n i64)");
    exec(
        &mut s,
        "INSERT INTO small SELECT g, g FROM generate_series(1, 5) g",
    );
    exec(&mut s, "CREATE TABLE big (id i64 PRIMARY KEY, pad text)");
    exec(
        &mut s,
        "INSERT INTO big SELECT g, lpad(g::text, 300, 'z') FROM generate_series(1, 20000) g",
    );
    drop(s);
    db.close().unwrap();

    let db = open(&path);
    let (interiors, nodes) = cat_tree_interiors(&db);
    assert!(
        !interiors.is_empty() && nodes >= 8,
        "the catalog should be a tree of several levels: {nodes} nodes, {} interiors",
        interiors.len()
    );
    assert_clean(&db, "after reopen");
    let mut s = db.session(SessionOptions::default()).unwrap();
    exec(&mut s, "DROP TABLE big");
    let high_water = |db: &Database| db.0.storage.lock().unwrap().page_count;
    let peak = high_water(&db);
    let mut deferred_catalog = false;
    let mut retained_root = 0;
    for k in 0..900 {
        let (before, _) = cat_tree_interiors(&db);
        let root_before = cat_root_page(&db);
        match k % 3 {
            0 => exec(
                &mut s,
                &format!(
                    "UPDATE t SET pad = 'r{k}' || repeat('y', 200), n = n + 7 WHERE id = {}",
                    1 + k % 2000
                ),
            ),
            1 => exec(
                &mut s,
                &format!("INSERT INTO small VALUES ({}, {k})", 1000 + k),
            ),
            _ => exec(&mut s, "SELECT nextval('sq')"),
        }
        // A catalog interior that keys a remap entry kept its page while a child under it moved.
        let parents = db.0.storage.lock().unwrap().paging.remap().parents();
        deferred_catalog = deferred_catalog || parents.iter().any(|p| before.contains(p));
        if k % 3 != 0 && cat_root_page(&db) == root_before {
            retained_root += 1;
        }
    }
    assert!(deferred_catalog, "no commit deferred a catalog interior");
    assert!(
        retained_root > 0,
        "every state change moved the catalog tree's root"
    );
    let now = high_water(&db);
    assert!(
        now < peak,
        "the file never shortened after the drop: high-water {now}, peak {peak}"
    );
    assert_clean(&db, "after the commits");
    // nextval advances between the two reads, so it is left out of the comparison.
    let count = |s: &mut Session| -> Vec<Vec<Value>> {
        s.query(
            "SELECT (SELECT count(*) FROM small), (SELECT sum(n) FROM t), \
             (SELECT count(*) FROM longv)",
            &[],
        )
        .unwrap()
        .map(|r| r.map(jed::Row::into_values))
        .collect::<Result<_>>()
        .unwrap()
    };
    let want = count(&mut s);
    drop(s);
    db.close().unwrap();
    let db = open(&path);
    assert_clean(&db, "after the second reopen");
    let mut s = db.session(SessionOptions::default()).unwrap();
    assert_eq!(count(&mut s), want, "after reopen");
    exec(&mut s, "SELECT nextval('sq')");

    // A page-identical backup copies the catalog tree's nodes and the overflow chain of the long
    // view's body with everything else (spec/pageservice/README.md §6.6).
    let dest = tmp("catalog-tree-backup.jed");
    db.backup(&dest, BackupForm::PageIdentical)
        .unwrap_or_else(|e| panic!("page-identical backup: {}", e.message()));
    let cp = open(&dest);
    assert_clean(&cp, "the backup");
    let mut cs = cp.session(SessionOptions::default()).unwrap();
    let rows: Vec<Vec<Value>> = cs
        .query("SELECT count(*) FROM longv", &[])
        .unwrap()
        .map(|r| r.map(jed::Row::into_values))
        .collect::<Result<_>>()
        .unwrap();
    assert_eq!(rows.len(), 1, "the backup's long view");
}

/// The storage limit's repair exemption (memory.md §8.3) must not admit a commit that grows the
/// catalog, and a commit keeps that fact if it is planned a second time: the second plan finds
/// the catalog tree already edited.
#[test]
fn catalog_tree_growth_survives_replan() {
    let db = Database::create_memory(MemoryOptions::default()).unwrap();
    let mut s = db.session(SessionOptions::default()).unwrap();
    exec(&mut s, "CREATE TABLE t (id i32 PRIMARY KEY, v text)");
    exec(
        &mut s,
        "INSERT INTO t SELECT g, lpad(g::text, 1000, 'x') FROM generate_series(0, 199) g",
    );
    // The update's old path is on the free list (incremental-reclaim.md §10), reusable by the next
    // commit.
    exec(&mut s, "UPDATE t SET v = v || 'y' WHERE id < 20");
    db.set_max_storage_bytes(
        "main",
        crate::Limit::effective((db.storage_bytes("main").unwrap()) as u64),
    )
    .unwrap();
    // A view whose definition needs more pages than the update freed. It stages no row.
    let mut x: u64 = 88172645463325252;
    let literals: Vec<String> = (0..400)
        .map(|_| {
            let mut lit = String::from("'");
            for _ in 0..32 {
                x ^= x << 13;
                x ^= x >> 7;
                x ^= x << 17;
                lit.push_str(&format!("{x:016x}"));
            }
            lit.push('\'');
            lit
        })
        .collect();
    let before = db.storage_bytes("main").unwrap();
    let result = s.execute(
        &format!(
            "CREATE VIEW wide AS SELECT id FROM t WHERE v IN ({})",
            literals.join(", ")
        ),
        &[],
    );
    let code = result.err().map(|e| e.code().to_string());
    assert_eq!(
        code.as_deref(),
        Some("54P06"),
        "a view that grows the catalog past the limit (storage {before} -> {})",
        db.storage_bytes("main").unwrap()
    );
}

/// A from-scratch image builds its catalog tree from the catalog's entries (format.md *Catalog*),
/// so two databases that hold the same catalog and rows have byte-identical images however their
/// DDL was ordered and whatever else was created and dropped on the way.
#[test]
fn catalog_tree_image_ignores_ddl_history() {
    const TABLES: usize = 30;
    let fill = |s: &mut Session, i: usize| {
        exec(
            s,
            &format!("CREATE TABLE h{i:02} (id i64 PRIMARY KEY, a text, b i64, c text)"),
        );
        exec(
            s,
            &format!(
                "INSERT INTO h{i:02} SELECT g, 'v' || g, g % 13, lpad(g::text, 20, 'q') \
                 FROM generate_series(1, 300) g"
            ),
        );
    };
    let image = |db: &Database| committed(db).to_image(8192, 1).unwrap();

    let a = Database::create_memory(MemoryOptions::default()).unwrap();
    let mut sa = a.session(SessionOptions::default()).unwrap();
    for i in 0..TABLES {
        fill(&mut sa, i);
    }
    for i in 0..TABLES {
        exec(&mut sa, &format!("ANALYZE h{i:02}"));
    }

    let b = Database::create_memory(MemoryOptions::default()).unwrap();
    let mut sb = b.session(SessionOptions::default()).unwrap();
    for i in (0..TABLES).rev() {
        exec(
            &mut sb,
            &format!("CREATE TABLE scratch{i:02} (id i64 PRIMARY KEY, pad text)"),
        );
        fill(&mut sb, i);
        if i % 3 == 0 {
            exec(&mut sb, &format!("ANALYZE h{i:02}"));
        }
    }
    for i in 0..TABLES {
        exec(&mut sb, &format!("DROP TABLE scratch{i:02}"));
        exec(&mut sb, &format!("ANALYZE h{i:02}"));
    }

    let (_, nodes) = cat_tree_interiors(&a);
    assert!(
        nodes >= 8,
        "the catalog should span several leaves: {nodes} nodes"
    );
    let (ia, ib) = (image(&a), image(&b));
    assert_eq!(ia.len(), ib.len(), "image sizes differ");
    if let Some(off) = ia.iter().zip(&ib).position(|(x, y)| x != y) {
        panic!("images differ at byte {off} (page {})", off / 8192);
    }
}
