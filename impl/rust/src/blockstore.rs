//! The storage-host seam — the five-method byte device a [`Pager`](crate::pager) composes
//! (spec/design/hosts.md §2/§3). A `BlockStore` is the per-platform byte backing for one database
//! file: an opaque, growable byte file addressed by byte offset + length, with **no** notion of pages,
//! meta slots, or the B-tree (those live in the pager *above* this seam, hosts.md §2). Keeping the host
//! surface this small is what lets every host — `std::fs`, OPFS, an encrypting/replicating wrap, even a
//! pure in-memory `Vec` — be a thin adapter that cannot drift.
//!
//! This seam first shipped the **file** host ([`FileBlockStore`]); the B+tree reshape's B3 slice adds
//! the pure [`MemoryBlockStore`] host so later work can route in-memory and temp stores through the
//! same pager. The file-specific bits (`open`, the data-only `fdatasync`, the durable-grow
//! `set_len`+`fsync`) live in `FileBlockStore`; the *policy* — page math, the 1 MiB preallocation
//! chunk, which barrier to call, the fault-injection seam — stays in the host-independent [`Pager`]
//! (hosts.md §3).

use std::fs::File;
use std::io::{Seek, SeekFrom, Write};
use std::sync::Arc;

#[cfg(not(any(unix, windows)))]
use std::io::Read;

use crate::error::{EngineError, Result, SqlState};

/// A storage host: the byte backing for one database file (spec/design/hosts.md §1/§2). The pager
/// converts a page index to a byte offset (`offset = index × page_size`) and drives this device; the
/// host knows only offsets and lengths. `Send` so the pager (held behind a `Mutex` in
/// [`SharedPaging`](crate::paging)) can be shared across the concurrency layer's threads.
pub(crate) trait BlockStore: Send {
    /// Only local files opt into contiguous scan reads. Other hosts keep
    /// their own page sharing, batching or fault injection semantics.
    fn coalesce_reads(&self) -> bool {
        false
    }
    /// Read `len` bytes at byte `offset`. A short read past [`size`](BlockStore::size) is the host's
    /// error, surfaced as `58030 io_error` (hosts.md §2.1).
    fn read_at(&mut self, offset: u64, len: usize) -> Result<Vec<u8>>;
    /// Like read_at, with a reusable destination for validation reads.
    fn read_into(&mut self, offset: u64, len: usize, buf: &mut Vec<u8>) -> Result<()> {
        *buf = self.read_at(offset, len)?;
        Ok(())
    }
    /// [`read_at`](BlockStore::read_at) as a shared, immutable buffer. A host that already holds the
    /// bytes in that form (the in-memory host's whole-page blocks) returns them without a copy, so a
    /// cached page shares the host's bytes; every other host reads a fresh buffer.
    fn read_shared(&mut self, offset: u64, len: usize) -> Result<Arc<Vec<u8>>> {
        Ok(Arc::new(self.read_at(offset, len)?))
    }
    /// Stage a write of `bytes` at byte `offset`. **Staged, not durable** — only
    /// [`sync`](BlockStore::sync) (or the grow in [`set_size`](BlockStore::set_size)) makes a prior
    /// `write_at` durable (hosts.md §2.1). Positioned: it must not move a shared cursor.
    fn write_at(&mut self, offset: u64, bytes: &[u8]) -> Result<()>;
    /// The **data-only** durability barrier (`fdatasync`): after it returns, every prior in-region
    /// `write_at` is durable, *without* flushing a file-size/inode-timestamp metadata journal — the
    /// per-commit chokepoint (hosts.md §2.1, spec/design/pager.md §7). A host lacking a data-only
    /// barrier may implement this as a full `fsync` (correct, just slower).
    fn sync(&mut self) -> Result<()>;
    /// A validated synchronous commit may extend this store with its page writes and cover
    /// allocation, file length and contents together at the final barrier (pager.md §7).
    fn can_stage_growth(&self) -> bool {
        false
    }
    /// Fill the unused tail of the last growth step with one bounded write.
    fn stage_slack(&mut self, offset: u64, len: usize) -> Result<()> {
        self.write_at(offset, &vec![0; len])
    }
    /// Full barrier for a commit that extended the file. A store whose usual barrier covers
    /// growth already (the simulator) can use the default.
    fn sync_growth(&mut self) -> Result<()> {
        self.sync()
    }
    /// The current file length in bytes.
    fn size(&mut self) -> Result<u64>;
    /// Durably grow (allocate **real** zero blocks + a full `fsync`) or truncate the file to `bytes` —
    /// the **metadata** barrier (hosts.md §2.1). After it returns, bytes in `[old_size, bytes)` read
    /// back as zero **and** the allocation is durable, so a later in-region `write_at` + data-only
    /// `sync` need not flush a file-growth journal. Truncation (`bytes < size`) needs no barrier.
    fn set_size(&mut self, bytes: u64) -> Result<()>;
    /// Whether [`sync`](BlockStore::sync) skips its durability barrier (`fsync=off`, api.md §2.1),
    /// so a compaction rewriting this store's file (api.md §2.6) applies the same setting.
    fn skips_sync(&self) -> bool {
        false
    }
    /// Drop writes buffered for a commit that failed. Only a page client's store buffers them
    /// (spec/design/page-service.md §5.6); every other host writes through.
    fn discard_pending(&mut self) {}
    /// Whether [`read_pages`](BlockStore::read_pages) fetches its pages in one request, so scans
    /// read ahead through it (a page client, spec/design/page-service.md §5.3). Every other host
    /// reads page by page and scans fault one leaf at a time.
    fn batches_reads(&self) -> bool {
        false
    }
    /// Read the whole pages at `indices`.
    fn read_pages(&mut self, indices: &[u32], page_size: u32) -> Result<Vec<Vec<u8>>> {
        indices
            .iter()
            .map(|&index| self.read_at(u64::from(index) * u64::from(page_size), page_size as usize))
            .collect()
    }
}

/// The **file** storage host (spec/design/hosts.md §4): a `std::fs::File`, safe positioned reads on
/// Unix/Windows with a portable `seek`+`read_exact` fallback, cursor-based writes, a data-only
/// `fdatasync` barrier ([`sync`](FileBlockStore::sync)), and durable-grow `write`+`sync_all`
/// ([`set_size`](FileBlockStore::set_size)). Pure `std::fs`, no dependency, memory-safe
/// (CLAUDE.md §13). The file is closed when this value drops (RAII), so the pager needs no explicit
/// `close`.
pub(crate) struct FileBlockStore {
    file: File,
    /// `fsync=off` (the host setting, api.md §2.1): make [`sync`](FileBlockStore::sync) and the
    /// durable-grow `sync_all` no-ops. The commit writes the same bytes in the same order; only the
    /// flush to the platter is skipped. DEV/TESTING only — durable across a process crash (the OS page
    /// cache still flushes) but NOT across an OS crash / power loss. Default `false` (fsync on).
    no_sync: bool,
}

impl FileBlockStore {
    /// Adopt an already-open (read, or read+write) file as the byte backing. The host layer
    /// (`file.rs`) opens the file — mapping a missing path to `58P01`, an existing one on `create` to
    /// `58P02` — and hands the open handle here. `no_sync` selects `fsync=off` (dev/testing).
    pub(crate) fn new(file: File, no_sync: bool) -> FileBlockStore {
        FileBlockStore { file, no_sync }
    }
}

impl BlockStore for FileBlockStore {
    fn coalesce_reads(&self) -> bool {
        true
    }

    fn skips_sync(&self) -> bool {
        self.no_sync
    }

    fn read_at(&mut self, offset: u64, len: usize) -> Result<Vec<u8>> {
        let mut buf = Vec::new();
        self.read_into(offset, len, &mut buf)?;
        Ok(buf)
    }

    fn read_into(&mut self, offset: u64, len: usize, buf: &mut Vec<u8>) -> Result<()> {
        buf.resize(len, 0);
        file_read_exact_at(&mut self.file, buf, offset).map_err(io_error)
    }

    fn write_at(&mut self, offset: u64, bytes: &[u8]) -> Result<()> {
        file_write_all_at(&mut self.file, bytes, offset).map_err(io_error)
    }

    fn sync(&mut self) -> Result<()> {
        if self.no_sync {
            return Ok(()); // fsync=off (api.md §2.1): skip the durability barrier — dev/testing only.
        }
        // `sync_data` (fdatasync), not `sync_all`: an overwrite into the preallocated region flushes
        // only data, never a file-size/inode-timestamp metadata journal (spec/design/pager.md §7).
        self.file.sync_data().map_err(io_error)
    }

    fn can_stage_growth(&self) -> bool {
        true
    }

    fn sync_growth(&mut self) -> Result<()> {
        if !self.no_sync {
            self.file.sync_all().map_err(io_error)?;
        }
        Ok(())
    }

    fn size(&mut self) -> Result<u64> {
        Ok(self.file.metadata().map_err(io_error)?.len())
    }

    fn set_size(&mut self, bytes: u64) -> Result<()> {
        let cur = self.file.metadata().map_err(io_error)?.len();
        if bytes > cur {
            // Grow with **real** zero blocks, then a **full** `sync_all`: the block allocation + the
            // new file size must be durable before a later in-region commit relies on it (else the
            // per-commit data-only `sync` would have to flush that metadata — spec/design/pager.md §7).
            let zeros = vec![0u8; (bytes - cur) as usize];
            self.file.seek(SeekFrom::Start(cur)).map_err(io_error)?;
            self.file.write_all(&zeros).map_err(io_error)?;
            self.sync_growth()?;
        } else if bytes < cur {
            self.file.set_len(bytes).map_err(io_error)?; // truncate; no barrier needed
        }
        Ok(())
    }
}

/// Safe `pread`-style I/O where the standard library exposes it. Unlike `seek` + `read_exact`, this
/// is one positioned read operation for the usual full-page case and leaves the file cursor alone.
#[cfg(unix)]
fn file_read_exact_at(file: &mut File, buf: &mut [u8], offset: u64) -> std::io::Result<()> {
    use std::os::unix::fs::FileExt;

    file.read_exact_at(buf, offset)
}

/// Windows' safe standard-library positioned primitive may return a short read, so retain
/// `read_exact` semantics with a small retry loop without touching the shared file cursor.
#[cfg(windows)]
fn file_read_exact_at(file: &mut File, buf: &mut [u8], offset: u64) -> std::io::Result<()> {
    use std::os::windows::fs::FileExt;

    let mut read = 0usize;
    while read < buf.len() {
        let at = offset.checked_add(read as u64).ok_or_else(|| {
            std::io::Error::new(std::io::ErrorKind::InvalidInput, "offset overflow")
        })?;
        let n = file.seek_read(&mut buf[read..], at)?;
        if n == 0 {
            return Err(std::io::Error::from(std::io::ErrorKind::UnexpectedEof));
        }
        read += n;
    }
    Ok(())
}

/// WASI and any future target without a safe standard-library positioned-read trait keep the
/// correct portable implementation. The `BlockStore` is already driven through `&mut self` behind
/// the pager lock, so moving its private cursor is safe; only the extra seek syscall remains.
#[cfg(not(any(unix, windows)))]
fn file_read_exact_at(file: &mut File, buf: &mut [u8], offset: u64) -> std::io::Result<()> {
    file.seek(SeekFrom::Start(offset))?;
    file.read_exact(buf)
}

/// The write half of [`file_read_exact_at`]: one positioned `pwrite` per page instead of a seek and
/// a write.
#[cfg(unix)]
fn file_write_all_at(file: &mut File, buf: &[u8], offset: u64) -> std::io::Result<()> {
    use std::os::unix::fs::FileExt;

    file.write_all_at(buf, offset)
}

/// Windows' positioned write may be short, so loop to keep `write_all` semantics.
#[cfg(windows)]
fn file_write_all_at(file: &mut File, buf: &[u8], offset: u64) -> std::io::Result<()> {
    use std::os::windows::fs::FileExt;

    let mut written = 0usize;
    while written < buf.len() {
        let at = offset.checked_add(written as u64).ok_or_else(|| {
            std::io::Error::new(std::io::ErrorKind::InvalidInput, "offset overflow")
        })?;
        let n = file.seek_write(&buf[written..], at)?;
        if n == 0 {
            return Err(std::io::Error::from(std::io::ErrorKind::WriteZero));
        }
        written += n;
    }
    Ok(())
}

/// The portable form, for a target without a positioned-write trait.
#[cfg(not(any(unix, windows)))]
fn file_write_all_at(file: &mut File, buf: &[u8], offset: u64) -> std::io::Result<()> {
    file.seek(SeekFrom::Start(offset))?;
    file.write_all(buf)
}

/// The store a pager holds after compaction closed its file (spec/design/api.md §2.6): the database
/// now lives in a replacement store, so any snapshot still bound to this pager fails closed with
/// `58030` instead of reading pages of the old layout.
pub(crate) struct ClosedBlockStore;

impl ClosedBlockStore {
    fn error() -> EngineError {
        EngineError::new(
            SqlState::IoError,
            "database storage was replaced by compaction; close and reopen the handle",
        )
    }
}

impl BlockStore for ClosedBlockStore {
    fn read_at(&mut self, _offset: u64, _len: usize) -> Result<Vec<u8>> {
        Err(Self::error())
    }

    fn write_at(&mut self, _offset: u64, _bytes: &[u8]) -> Result<()> {
        Err(Self::error())
    }

    fn sync(&mut self) -> Result<()> {
        Err(Self::error())
    }

    fn size(&mut self) -> Result<u64> {
        Err(Self::error())
    }

    fn set_size(&mut self, _bytes: u64) -> Result<()> {
        Err(Self::error())
    }
}

/// The byte store of revoked storage: a page-service owner that released ownership no longer touches
/// the file (spec/pageservice/README.md §6.5), so every operation fails with the revocation's error.
pub(crate) struct RevokedBlockStore(pub(crate) EngineError);

impl BlockStore for RevokedBlockStore {
    fn read_at(&mut self, _offset: u64, _len: usize) -> Result<Vec<u8>> {
        Err(self.0.clone())
    }

    fn write_at(&mut self, _offset: u64, _bytes: &[u8]) -> Result<()> {
        Err(self.0.clone())
    }

    fn sync(&mut self) -> Result<()> {
        Err(self.0.clone())
    }

    fn size(&mut self) -> Result<u64> {
        Err(self.0.clone())
    }

    fn set_size(&mut self, _bytes: u64) -> Result<()> {
        Err(self.0.clone())
    }
}

/// The pure in-memory storage host (bplus-reshape.md B3): a growable byte image with the same
/// positioned-read/write and zero-fill growth semantics as a file host, but with no durability work
/// to do. It is the block-device building block for both in-memory databases (B3) and, since the
/// temp-blockstore slice, per-domain session-local TEMP-table stores (`Storage::new_temp`,
/// spec/design/temp-tables.md §6) — each rides the same pager + packed-leaf read path, with
/// within-session compaction reclaiming its copy-on-write orphans (a temp store is never reopened).
///
/// The image is kept in blocks of the database's page size (named by the image's meta header), so
/// growth appends blocks instead of copying the image, and a whole-page read
/// ([`read_shared`](BlockStore::read_shared)) returns the stored block itself: a cached leaf shares
/// the store's bytes rather than holding a second copy. A block another holder still shares is
/// never written in place — a write to it installs a fresh copy — so a reader keeps exactly what it
/// read.
pub(crate) struct MemoryBlockStore {
    /// The block size in bytes.
    block: usize,
    /// The image, `block` bytes per block. Bytes of the last block past `len` are zero.
    blocks: Vec<Arc<Vec<u8>>>,
    /// The image length in bytes.
    len: usize,
    /// One zero block, shared by every grown block until it is written.
    zero: Arc<Vec<u8>>,
}

/// The block size of an image too short to name its page size (no database image yet).
const MEMORY_DEFAULT_BLOCK: usize = 4096;

impl MemoryBlockStore {
    /// Adopt `bytes` as the initial image, split into page-size blocks.
    pub(crate) fn new(bytes: Vec<u8>) -> MemoryBlockStore {
        // The page size is the u32 at offset 8 of the meta header (format.md), as the pager reads it.
        let block = match bytes.get(8..12) {
            Some(b) => {
                let size = u32::from_be_bytes([b[0], b[1], b[2], b[3]]) as usize;
                if (256..=65536).contains(&size) && size.is_power_of_two() {
                    size
                } else {
                    MEMORY_DEFAULT_BLOCK
                }
            }
            None => MEMORY_DEFAULT_BLOCK,
        };
        let blocks = bytes
            .chunks(block)
            .map(|chunk| {
                let mut b = chunk.to_vec();
                b.resize(block, 0);
                Arc::new(b)
            })
            .collect();
        MemoryBlockStore {
            block,
            blocks,
            len: bytes.len(),
            zero: Arc::new(vec![0; block]),
        }
    }

    /// Grow the image to `end` bytes with zeros.
    fn grow(&mut self, end: usize) {
        let need = end.div_ceil(self.block);
        while self.blocks.len() < need {
            self.blocks.push(Arc::clone(&self.zero));
        }
        self.len = end;
    }
}

impl BlockStore for MemoryBlockStore {
    fn read_at(&mut self, offset: u64, len: usize) -> Result<Vec<u8>> {
        let mut buf = Vec::new();
        self.read_into(offset, len, &mut buf)?;
        Ok(buf)
    }

    fn read_into(&mut self, offset: u64, len: usize, out: &mut Vec<u8>) -> Result<()> {
        let end = checked_end(offset, len)?;
        if end > self.len {
            return Err(io_error(std::io::Error::from(
                std::io::ErrorKind::UnexpectedEof,
            )));
        }
        out.clear();
        out.reserve_exact(len);
        let mut at = offset as usize;
        while at < end {
            let (i, lo) = (at / self.block, at % self.block);
            let hi = (lo + (end - at)).min(self.block);
            out.extend_from_slice(&self.blocks[i][lo..hi]);
            at += hi - lo;
        }
        Ok(())
    }

    fn read_shared(&mut self, offset: u64, len: usize) -> Result<Arc<Vec<u8>>> {
        let end = checked_end(offset, len)?;
        if len == self.block && offset as usize % self.block == 0 && end <= self.len {
            return Ok(Arc::clone(&self.blocks[offset as usize / self.block]));
        }
        Ok(Arc::new(self.read_at(offset, len)?))
    }

    fn write_at(&mut self, offset: u64, bytes: &[u8]) -> Result<()> {
        let end = checked_end(offset, bytes.len())?;
        if end > self.len {
            self.grow(end);
        }
        let mut at = offset as usize;
        while at < end {
            let (i, lo) = (at / self.block, at % self.block);
            let hi = (lo + (end - at)).min(self.block);
            let src = &bytes[at - offset as usize..at - offset as usize + (hi - lo)];
            if hi - lo == self.block {
                self.blocks[i] = Arc::new(src.to_vec());
            } else {
                // A block another holder shares is copied first (`make_mut`), so it keeps its bytes.
                Arc::make_mut(&mut self.blocks[i])[lo..hi].copy_from_slice(src);
            }
            at += hi - lo;
        }
        Ok(())
    }

    fn sync(&mut self) -> Result<()> {
        Ok(())
    }

    fn size(&mut self) -> Result<u64> {
        Ok(self.len as u64)
    }

    fn set_size(&mut self, bytes: u64) -> Result<()> {
        let bytes = usize::try_from(bytes).map_err(|_| {
            EngineError::new(
                SqlState::IoError,
                "I/O error: memory block store size overflow",
            )
        })?;
        if bytes >= self.len {
            self.grow(bytes);
            return Ok(());
        }
        self.blocks.truncate(bytes.div_ceil(self.block));
        // Zero the cut-off tail of the last block, so a later growth reads it back as zero.
        let tail = bytes % self.block;
        if tail != 0
            && let Some(last) = self.blocks.last_mut()
            && last[tail..].iter().any(|&b| b != 0)
        {
            Arc::make_mut(last)[tail..].fill(0);
        }
        self.len = bytes;
        Ok(())
    }
}

/// The **scratch** storage host for a spilled session-local temp domain (spec/design/temp-tables.md
/// §6): a private scratch file from the spill host ([`crate::spillhost`]), never the database file. A
/// temp domain is never reopened and has no durability barrier, so `sync` and the grow barrier are
/// no-ops. Under the OS host the file is unlinked as soon as it is created where the OS allows an
/// open file to be unlinked (so a crash leaves nothing behind); dropping this store deletes it.
pub(crate) struct ScratchBlockStore {
    file: Box<dyn crate::spillhost::SpillFile>,
}

impl ScratchBlockStore {
    /// Create an empty scratch file through `spill` (the `"temp"` kind).
    pub(crate) fn create(spill: &dyn crate::spillhost::SpillHost) -> Result<ScratchBlockStore> {
        Ok(ScratchBlockStore {
            file: spill.create(crate::spillhost::SpillKind::Temp)?,
        })
    }
}

impl BlockStore for ScratchBlockStore {
    fn read_at(&mut self, offset: u64, len: usize) -> Result<Vec<u8>> {
        let mut buf = Vec::new();
        self.read_into(offset, len, &mut buf)?;
        Ok(buf)
    }

    fn read_into(&mut self, offset: u64, len: usize, buf: &mut Vec<u8>) -> Result<()> {
        checked_end(offset, len)?;
        buf.resize(len, 0);
        crate::spillhost::read_exact_at(self.file.as_ref(), offset, buf).map_err(io_error)
    }

    fn write_at(&mut self, offset: u64, bytes: &[u8]) -> Result<()> {
        checked_end(offset, bytes.len())?;
        self.file.write_at(offset, bytes).map_err(io_error)
    }

    fn sync(&mut self) -> Result<()> {
        Ok(())
    }

    fn size(&mut self) -> Result<u64> {
        self.file.size().map_err(io_error)
    }

    /// Grow (with zeros) or truncate; a scratch file has no durable-grow barrier.
    fn set_size(&mut self, bytes: u64) -> Result<()> {
        self.file.truncate(bytes).map_err(io_error)
    }

    fn skips_sync(&self) -> bool {
        true
    }
}

fn io_error(e: std::io::Error) -> EngineError {
    EngineError::new(SqlState::IoError, format!("I/O error: {e}")).with_io(e)
}

fn checked_end(offset: u64, len: usize) -> Result<usize> {
    let end = offset
        .checked_add(len as u64)
        .ok_or_else(|| EngineError::new(SqlState::IoError, "I/O error: offset overflow"))?;
    usize::try_from(end)
        .map_err(|_| EngineError::new(SqlState::IoError, "I/O error: offset overflow"))
}

#[cfg(test)]
mod tests {
    use std::fs::OpenOptions;
    use std::io::{Seek, SeekFrom, Write};

    use std::sync::Arc;

    use super::{BlockStore, FileBlockStore, MemoryBlockStore};

    #[cfg(any(unix, windows))]
    #[test]
    fn file_block_store_read_is_positioned_and_exact() {
        let nonce = std::time::SystemTime::now()
            .duration_since(std::time::UNIX_EPOCH)
            .unwrap()
            .as_nanos();
        let path = std::env::temp_dir().join(format!(
            "jed-blockstore-positioned-read-{}-{nonce}.tmp",
            std::process::id(),
        ));
        let mut file = OpenOptions::new()
            .read(true)
            .write(true)
            .create_new(true)
            .open(&path)
            .unwrap();
        file.write_all(b"0123456789").unwrap();
        file.seek(SeekFrom::Start(3)).unwrap();
        let mut store = FileBlockStore::new(file, true);

        assert_eq!(store.read_at(5, 3).unwrap(), b"567");
        assert_eq!(store.file.stream_position().unwrap(), 3);
        let err = store.read_at(8, 3).unwrap_err();
        assert_eq!(err.code(), "58030");
        assert_eq!(store.file.stream_position().unwrap(), 3);

        drop(store);
        std::fs::remove_file(path).unwrap();
    }

    #[test]
    fn memory_block_store_grows_with_zero_fill_and_copies_reads() {
        let mut store = MemoryBlockStore::new(vec![1, 2, 3]);

        store.set_size(6).unwrap();
        assert_eq!(store.read_at(0, 6).unwrap(), vec![1, 2, 3, 0, 0, 0]);

        store.write_at(2, &[9, 8, 7]).unwrap();
        assert_eq!(store.read_at(0, 6).unwrap(), vec![1, 2, 9, 8, 7, 0]);

        let mut copy = store.read_at(0, 3).unwrap();
        copy[0] = 99;
        assert_eq!(store.read_at(0, 3).unwrap(), vec![1, 2, 9]);

        store.set_size(4).unwrap();
        assert_eq!(store.size().unwrap(), 4);
        assert_eq!(store.read_at(0, 4).unwrap(), vec![1, 2, 9, 8]);
    }

    // A whole-page read shares the stored block; a later write installs a fresh one, so the reader
    // keeps what it read, and growth past a page reads back zero.
    #[test]
    fn memory_block_store_shares_whole_pages_and_copies_on_write() {
        let mut image = vec![0u8; 2 * 256];
        image[8..12].copy_from_slice(&256u32.to_be_bytes());
        image[256] = 7;
        let mut store = MemoryBlockStore::new(image);
        let page = store.read_shared(256, 256).unwrap();
        assert_eq!(page[0], 7);
        assert!(Arc::ptr_eq(&page, &store.read_shared(256, 256).unwrap()));
        store.write_at(257, &[9]).unwrap();
        assert_eq!((page[0], page[1]), (7, 0));
        assert_eq!(store.read_at(256, 2).unwrap(), vec![7, 9]);
        store.write_at(256, &[5; 256]).unwrap();
        assert_eq!(page[0], 7);
        assert_eq!(store.read_shared(256, 256).unwrap()[255], 5);
        store.set_size(300).unwrap();
        store.set_size(1024).unwrap();
        assert_eq!(store.read_at(296, 8).unwrap(), vec![5, 5, 5, 5, 0, 0, 0, 0]);
        assert_eq!(store.read_at(512, 512).unwrap(), vec![0; 512]);
        store.write_at(1000, &[1; 48]).unwrap();
        assert_eq!(store.size().unwrap(), 1048);
        assert_eq!(store.read_at(1020, 4).unwrap(), vec![1; 4]);
    }

    #[test]
    fn memory_block_store_short_read_is_io_error() {
        let mut store = MemoryBlockStore::new(vec![1, 2, 3]);
        let err = store.read_at(2, 2).unwrap_err();
        assert_eq!(err.code(), "58030");
    }
}
