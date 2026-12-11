//! Public sessions over a counting byte device: the shared scenarios assert storage effects,
//! which sqllogictest cannot observe. No mocked commit or serializer.
use super::*;
use crate::blockstore::{BlockStore, MemoryBlockStore};
use crate::pager::Pager;

struct Counts {
    store: MemoryBlockStore,
    page_size: usize,
    gist_reads: usize,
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

#[test]
fn gist_page_reads_follow_the_probe() {
    // Serialize from scratch, so no recovery manifest includes index pages.
    let db = Database::create_memory(MemoryOptions::default()).unwrap();
    let mut s = db.session(SessionOptions::default());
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
    assert_eq!(count.lock().unwrap().gist_reads, 0);
    let mut s = disk.session(SessionOptions::default());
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
fn unchanged_commits_preserve_bytes_and_skip_barriers() {
    let bytes = Engine::new().to_image(4096, 1).unwrap();
    let (db, count) = counting_db(bytes);
    let mut s = db.session(SessionOptions::default());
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
            s.begin(true).unwrap();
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
        if mode == "tx" || mode == "failed" {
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
    let mut s = db.session(SessionOptions::default());
    s.query_outcome("CREATE TABLE t (id i32 PRIMARY KEY)", &[])
        .unwrap();
    let before = std::fs::read(&path).unwrap();
    let version = db.version();
    s.begin(true).unwrap();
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
    let mut s = reopened.session(SessionOptions::default());
    let out = s.query_outcome("SELECT id FROM t", &[]).unwrap();
    match out {
        Outcome::Query { rows, .. } => assert_eq!(rows.len(), 1),
        _ => panic!("query"),
    }
    drop(s);
    drop(reopened);
    std::fs::remove_dir_all(dir).unwrap();
}
