//! Public sessions over a counting byte device: the shared scenarios assert storage effects,
//! which sqllogictest cannot observe. No mocked commit or serializer.
use super::*;
use crate::blockstore::{BlockStore, MemoryBlockStore};
use crate::pager::Pager;

struct Counts {
    store: MemoryBlockStore,
    page_size: usize,
    gist_reads: usize,
    gist_writes: usize,
    writes: usize,
    syncs: usize,
    grows: usize,
}
struct CountingStore(Arc<Mutex<Counts>>);
impl BlockStore for CountingStore {
    fn read_at(&mut self, offset: u64, len: usize) -> Result<Vec<u8>> {
        let mut c = self.0.lock().unwrap();
        let bytes = c.store.read_at(offset, len)?;
        if len == c.page_size && gist_page(&bytes) {
            c.gist_reads += 1;
        }
        Ok(bytes)
    }
    fn write_at(&mut self, offset: u64, bytes: &[u8]) -> Result<()> {
        let mut c = self.0.lock().unwrap();
        if bytes.len() == c.page_size && gist_page(bytes) {
            c.gist_writes += 1;
        }
        c.writes += 1;
        c.store.write_at(offset, bytes)
    }
    fn sync(&mut self) -> Result<()> {
        self.0.lock().unwrap().syncs += 1;
        Ok(())
    }
    fn size(&mut self) -> Result<u64> {
        self.0.lock().unwrap().store.size()
    }
    fn set_size(&mut self, size: u64) -> Result<()> {
        let mut c = self.0.lock().unwrap();
        c.grows += 1;
        c.store.set_size(size)
    }
}
fn image(count: &Arc<Mutex<Counts>>) -> Vec<u8> {
    let mut c = count.lock().unwrap();
    let n = c.store.size().unwrap() as usize;
    c.store.read_at(0, n).unwrap()
}
fn gist_page(bytes: &[u8]) -> bool {
    matches!(
        bytes[0],
        crate::gist::PAGE_GIST_LEAF | crate::gist::PAGE_GIST_INTERIOR
    )
}

fn counting_db(bytes: Vec<u8>) -> (Database, Arc<Mutex<Counts>>) {
    let count = Arc::new(Mutex::new(Counts {
        page_size: u32::from_be_bytes(bytes[8..12].try_into().unwrap()) as usize,
        gist_reads: 0,
        gist_writes: 0,
        store: MemoryBlockStore::new(bytes),
        writes: 0,
        syncs: 0,
        grows: 0,
    }));
    let mut engine = Engine::open_paged(
        Pager::from_store(Box::new(CountingStore(count.clone()))).unwrap(),
        64,
        &crate::Environment::default(),
        None,
    )
    .unwrap();
    engine.path = Some("counting-device".into());
    (Database::from_engine(engine), count)
}

const GIST_PAGE_SIZE: u32 = 256;

fn gist_counting_db() -> (Database, Arc<Mutex<Counts>>, usize) {
    // Serialize from scratch, so no recovery manifest includes index pages.
    // Small pages make a tree of several levels.
    let db = Database::create_memory(MemoryOptions {
        page_size: GIST_PAGE_SIZE,
        ..Default::default()
    })
    .unwrap();
    let mut s = db.session(SessionOptions::default()).unwrap();
    for sql in [
        "CREATE TABLE t (id i32 PRIMARY KEY, v i32)",
        "INSERT INTO t SELECT i,i FROM generate_series(1,240) i",
        "CREATE INDEX t_v ON t USING gist(v)",
    ] {
        s.query_outcome(sql, &[]).unwrap();
    }
    let bytes = db.serialize("main").unwrap();
    let size = u32::from_be_bytes(bytes[8..12].try_into().unwrap()) as usize;
    let pages = bytes.chunks_exact(size).filter(|p| gist_page(p)).count();
    let (disk, count) = counting_db(bytes);
    (disk, count, pages)
}

#[test]
fn gist_page_reads_follow_the_probe() {
    let (disk, count, pages) = gist_counting_db();
    assert_eq!(count.lock().unwrap().gist_reads, 0);
    let mut s = disk.session(SessionOptions::default()).unwrap();
    let Outcome::Query { rows, .. } = s
        .query_outcome("SELECT id FROM t WHERE v = 187", &[])
        .unwrap()
    else {
        panic!("expected rows")
    };
    assert_eq!(rows, vec![vec![crate::Value::Int(187)]]);
    let reads = count.lock().unwrap().gist_reads;
    assert!(
        reads > 0 && reads < pages / 2,
        "read {reads} of {pages} GiST pages"
    );
}

#[test]
fn gist_serialization_tracks_private_edits_during_staging() {
    let (db, _, _) = gist_counting_db();
    let snap = db.0.roots.read().unwrap().committed.clone();
    let key = gist_key(240, 240);
    let before = snap.to_image(GIST_PAGE_SIZE, 1).unwrap();

    // The read view still has the original leaf. Serialization must see the
    // writer's deletion before the next statement refresh.
    let mut writer = (*snap).clone();
    let mut meter = crate::cost::Meter::default();
    assert!(
        writer
            .index_store_mut("t_v")
            .remove_index_entry(&key, &mut meter)
            .unwrap()
    );
    let staged = writer.to_image(GIST_PAGE_SIZE, 1).unwrap();
    assert_ne!(staged, before);
    writer.refresh_gist_trees().unwrap();
    assert_eq!(writer.to_image(GIST_PAGE_SIZE, 1).unwrap(), staged);
    let savepoint = writer.clone();
    assert!(
        writer
            .index_store_mut("t_v")
            .insert_index_entry(key, &mut meter)
            .unwrap()
    );
    assert_eq!(writer.to_image(GIST_PAGE_SIZE, 1).unwrap(), before);
    assert_eq!(savepoint.to_image(GIST_PAGE_SIZE, 1).unwrap(), staged);
    assert_eq!(snap.to_image(GIST_PAGE_SIZE, 1).unwrap(), before);

    // The reversed edit can retain every original page, including the
    // root. A fresh serialization alone cannot prove physical reuse.
    let root = snap.index_store("t_v").disk_gist.as_ref().unwrap().root;
    let storage = db.0.storage.lock().unwrap();
    let write = writer
        .incremental_image(
            storage.page_size,
            storage.page_count,
            &[],
            true,
            Some(&storage.paging),
        )
        .unwrap();
    assert!(write.kept.contains(&root.page));
    assert!(!write.pages.iter().any(|(_, bytes)| gist_page(bytes)));
}

fn gist_key(id: i32, value: i32) -> Vec<u8> {
    let encode = |v: i32| (v ^ i32::MIN).to_be_bytes();
    crate::gist::scalar_leaf_key(&encode(value), &encode(id))
}

#[test]
fn gist_edit_and_commit_visit_only_changed_paths() {
    let (db, count, pages) = gist_counting_db();
    let prev = db.0.roots.read().unwrap().committed.clone();
    let mut next = (*prev).clone();
    let index = next.index_store_mut("t_v");
    let mut meter = crate::cost::Meter::default();
    assert!(
        index
            .remove_index_entry(&gist_key(240, 240), &mut meter)
            .unwrap()
    );
    assert!(
        index
            .insert_index_entry(gist_key(240, 241), &mut meter)
            .unwrap()
    );
    next.refresh_gist_trees().unwrap();
    let storage = db.0.storage.lock().unwrap();
    let write = next
        .incremental_image(
            storage.page_size,
            storage.page_count,
            &[],
            true,
            Some(&storage.paging),
        )
        .unwrap();
    let (live, _) = storage
        .live
        .after_ids(&write, &prev, &storage.paging)
        .unwrap();
    assert_eq!(live, storage.live);
    let reads = count.lock().unwrap().gist_reads;
    assert!(
        reads > 0 && reads < pages / 3,
        "edited through {reads} of {pages} GiST pages"
    );
}

#[test]
fn gist_commits_reuse_root_and_untouched_subtrees() {
    let (db, count, pages) = gist_counting_db();
    // Exercise planning and the orphan walk before any optional full
    // verification (which other tests turn on globally).
    {
        let prev = db.0.roots.read().unwrap().committed.clone();
        let mut next = (*prev).clone();
        let storage = db.0.storage.lock().unwrap();
        let write = next
            .incremental_image(
                storage.page_size,
                storage.page_count,
                &[],
                true,
                Some(&storage.paging),
            )
            .unwrap();
        let (live, _) = storage
            .live
            .after_ids(&write, &prev, &storage.paging)
            .unwrap();
        assert_eq!(live, storage.live);
        assert_eq!(count.lock().unwrap().gist_reads, 0);
    }
    let mut s = db.session(SessionOptions::default()).unwrap();
    s.execute("CREATE TABLE other (id i32 PRIMARY KEY)", &[])
        .unwrap();
    assert_eq!(count.lock().unwrap().gist_writes, 0);

    // A changed last leaf and its ancestors require new pages. A page's
    // first key alone cannot prove its remaining entries stayed the same.
    s.execute("UPDATE t SET v=241 WHERE id=240", &[]).unwrap();
    let written = count.lock().unwrap().gist_writes;
    assert!(
        written > 1 && written < pages / 2,
        "rewrote {written} of {pages} GiST pages"
    );
    let (reopened, _) = counting_db(image(&count));
    let mut reader = reopened.session(SessionOptions::default()).unwrap();
    for (v, id) in [(187, 187), (241, 240)] {
        let Outcome::Query { rows, .. } = reader
            .query_outcome(&format!("SELECT id FROM t WHERE v={v}"), &[])
            .unwrap()
        else {
            panic!("expected rows")
        };
        assert_eq!(rows, vec![vec![crate::Value::Int(id)]]);
    }
    // REINDEX starts fresh even when its result has the same bytes.
    s.execute("REINDEX INDEX t_v", &[]).unwrap();
    assert_eq!(count.lock().unwrap().gist_writes - written, pages);
    // No private candidate from a committed deletion may survive into
    // a later rebuild of the same key set.
    s.execute("DELETE FROM t", &[]).unwrap();
    let before = count.lock().unwrap().gist_writes;
    s.execute(
        "INSERT INTO t SELECT i,i FROM generate_series(1,240) i",
        &[],
    )
    .unwrap();
    assert_eq!(count.lock().unwrap().gist_writes - before, pages);
}

#[test]
fn unchanged_commits_preserve_bytes_and_skip_barriers() {
    let bytes = Engine::new().to_image(4096, 1).unwrap();
    let (db, count) = counting_db(bytes);
    let mut s = db.session(SessionOptions::default()).unwrap();
    for sql in [
        "CREATE TABLE t (id i32 PRIMARY KEY, v i32)",
        "INSERT INTO t VALUES (1, 1)",
        "CREATE SEQUENCE s",
    ] {
        s.query_outcome(sql, &[]).unwrap();
    }
    for line in include_str!("../../../spec/conformance/storage/unchanged_commits.tsv").lines() {
        if line.is_empty() || line.starts_with('#') {
            continue;
        }
        let fields: Vec<_> = line.splitn(3, '\t').collect();
        let (mode, delta, sql) = (fields[0], fields[1].parse::<u64>().unwrap(), fields[2]);
        let before = image(&count);
        let version = db.version();
        {
            let mut c = count.lock().unwrap();
            c.writes = 0;
            c.syncs = 0;
            c.grows = 0;
        }
        if mode != "auto" && mode != "script" {
            s.execute("BEGIN READ WRITE", &[]).map(|_| ()).unwrap();
        }
        let result = if mode == "script" {
            s.execute_script(sql).map(|_| ())
        } else {
            sql.split(';')
                .filter(|q| !q.trim().is_empty())
                .try_for_each(|q| s.query_outcome(q, &[]).map(|_| ()))
        };
        if mode == "failed" {
            assert!(result.is_err(), "{line}");
        } else {
            result.unwrap();
        }
        if mode == "failed" {
            assert_eq!(s.commit().unwrap_err().code(), "25P02");
        } else if mode == "tx" {
            s.commit().unwrap();
        }
        if mode == "rollback" {
            s.rollback().unwrap();
        }
        assert_eq!(db.version(), version + delta, "{line}");
        if delta == 0 {
            assert_eq!(image(&count), before, "{line}");
        }
        let c = count.lock().unwrap();
        if delta == 0 {
            assert_eq!((c.writes, c.syncs, c.grows), (0, 0, 0), "{line}");
        } else {
            assert!(c.writes > 0 && c.syncs > 0, "{line}");
        }
    }
}

#[test]
fn attachment_commit_leaves_main_unchanged() {
    let dir = std::env::temp_dir().join(format!("jed-noop-attach-{}", std::process::id()));
    std::fs::create_dir_all(&dir).unwrap();
    let path = dir.join("main.jed");
    let attached = dir.join("attached.jed");
    drop(Database::create(attached.clone(), CreateOptions::default()).unwrap());
    let db = Database::create(path.clone(), CreateOptions::default()).unwrap();
    db.attach("a", AttachSource::file(&attached), false)
        .unwrap();
    let mut s = db.session(SessionOptions::default()).unwrap();
    s.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY)", &[])
        .unwrap();
    let before = std::fs::read(&path).unwrap();
    let version = db.version();
    s.execute("BEGIN READ WRITE", &[]).map(|_| ()).unwrap();
    for sql in [
        "DELETE FROM t WHERE id = 999",
        "CREATE TABLE a.t (id i32 PRIMARY KEY)",
        "INSERT INTO a.t VALUES (1)",
    ] {
        s.query_outcome(sql, &[]).unwrap();
    }
    s.commit().unwrap();
    assert_eq!(db.version(), version);
    assert_eq!(std::fs::read(&path).unwrap(), before);
    let before = std::fs::read(&attached).unwrap();
    s.query_outcome("DELETE FROM a.t WHERE id = 999", &[])
        .unwrap();
    assert_eq!(std::fs::read(&attached).unwrap(), before);
    drop(s);
    db.detach("a").unwrap();
    drop(db);
    let reopened = Database::open(&attached).unwrap();
    let mut s = reopened.session(SessionOptions::default()).unwrap();
    let out = s.query_outcome("SELECT id FROM t", &[]).unwrap();
    match out {
        Outcome::Query { rows, .. } => assert_eq!(rows.len(), 1),
        _ => panic!("query"),
    }
    drop(s);
    drop(reopened);
    std::fs::remove_dir_all(dir).unwrap();
}
