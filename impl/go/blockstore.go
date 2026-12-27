package jed

// The storage-host seam — the byte device a pager composes (spec/design/hosts.md §2/§3). A blockStore
// is the per-platform byte backing for one database file: an opaque, growable byte file addressed by
// byte offset + length, with NO notion of pages, meta slots, or the B-tree (those live in the pager
// above this seam). Keeping the host surface this small is what lets every host — os.File, OPFS, an
// encrypting/replicating wrap, even a pure in-memory slice — be a thin adapter that cannot drift.
//
// This seam first shipped the file host (fileBlockStore); the B+tree reshape's B3 slice adds the pure
// memoryBlockStore host so later work can route in-memory and temp stores through the same pager. The
// file-specific bits (open, the data-only fdatasync, the durable-grow Sync) live in fileBlockStore,
// while the policy — page math, the 1 MiB preallocation chunk, which barrier each step needs, the
// fault-injection seam — stays in the host-independent pager (hosts.md §3).

import (
	"encoding/binary"
	"errors"
	"io"
	"os"
)

// blockStore is the byte backing for one database file (spec/design/hosts.md §1/§2). The pager
// converts a page index to a byte offset (off = index × pageSize) and drives this device; the host
// knows only offsets and lengths. The first five methods are the spec's §2 surface; close is a
// lifecycle method (a host owning an OS handle must be able to release it), not part of the data
// contract.
type blockStore interface {
	// readAt reads length bytes at byte off. A short read past size() is the host's error (58030).
	readAt(off int64, length int) ([]byte, error)
	// writeAt stages a write of p at byte off — staged, not durable until sync (or setSize's grow).
	// Positioned: it must not move a shared cursor (hosts.md §2.1).
	writeAt(off int64, p []byte) error
	// sync is the data-only durability barrier (fdatasync): every prior in-region writeAt becomes
	// durable WITHOUT a file-size/inode metadata journal (hosts.md §2.1, spec/design/pager.md §7). A
	// host lacking a data-only barrier may implement it as a full fsync (correct, just slower).
	sync() error
	// size is the current file length in bytes.
	size() (int64, error)
	// setSize durably grows (real zero blocks + a full fsync) or truncates to n — the metadata barrier
	// (hosts.md §2.1). After it returns, bytes in [old, n) read back as zero AND the allocation is
	// durable, so a later in-region writeAt + data-only sync need not flush a file-growth journal.
	setSize(n int64) error
	// close releases the backing (the OS file handle). Lifecycle, not part of the §2 data surface.
	close() error
}

// batchReader is a block store whose readPages fetches several pages in one request, so scans read
// ahead through it (a page client over the stream transport, spec/design/page-service.md §5.3). Every
// other host reads page by page and scans fault one leaf at a time.
type batchReader interface {
	batchesReads() bool
	readPages(indices []uint32) ([][]byte, error)
}

// A commitGrowthStore accepts extending positioned writes. Its full barrier
// covers file length, allocation and data together (validated-cow.md §1).
type commitGrowthStore interface {
	stageSlack(off int64, n int) error
	syncGrowth() error
}

// fileBlockStore is the file storage host (spec/design/hosts.md §4): an *os.File with positioned
// ReadAt/WriteAt (pread/pwrite — no shared cursor), a data-only fdatasync barrier (datasync, pure Go,
// no cgo — CLAUDE.md §2), and a durable-grow zero-write + full Sync.
type fileBlockStore struct {
	f *os.File
	// noSync makes the fdatasync barriers (sync, and the durable-grow full Sync) no-ops — the fsync=off
	// host setting (api.md §2.1). The commit writes the same bytes in the same order; only the flush to
	// the platter is skipped. DEV/TESTING only: durable across a process crash (the OS page cache still
	// flushes) but NOT across an OS crash / power loss. Default false (fsync on).
	noSync bool
}

func (s *fileBlockStore) readAt(off int64, length int) ([]byte, error) {
	buf := make([]byte, length)
	if err := s.readInto(off, buf); err != nil {
		return nil, err
	}
	return buf, nil
}

func (s *fileBlockStore) readInto(off int64, buf []byte) error {
	if _, err := s.f.ReadAt(buf, off); err != nil {
		return ioError(err)
	}
	return nil
}

func (s *fileBlockStore) writeAt(off int64, p []byte) error {
	if _, err := s.f.WriteAt(p, off); err != nil {
		return ioError(err)
	}
	return nil
}

func (s *fileBlockStore) sync() error {
	if s.noSync {
		return nil // fsync=off (api.md §2.1): skip the durability barrier — dev/testing only.
	}
	// datasync (fdatasync), not a full Sync: an overwrite into the preallocated region flushes only
	// data, never a file-size/inode-timestamp metadata journal (spec/design/pager.md §7). The
	// platform split lives in blockstore_datasync_*.go (Linux syscall.Fdatasync, pure Go, no cgo;
	// a full Sync fallback elsewhere).
	if err := datasync(s.f); err != nil {
		return ioError(err)
	}
	return nil
}

func (s *fileBlockStore) size() (int64, error) {
	info, err := s.f.Stat()
	if err != nil {
		return 0, ioError(err)
	}
	return info.Size(), nil
}

func (s *fileBlockStore) stageSlack(off int64, n int) error {
	return s.writeAt(off, make([]byte, n))
}

func (s *fileBlockStore) syncGrowth() error {
	if !s.noSync {
		if err := s.f.Sync(); err != nil {
			return ioError(err)
		}
	}
	return nil
}

func (s *fileBlockStore) setSize(n int64) error {
	info, err := s.f.Stat()
	if err != nil {
		return ioError(err)
	}
	cur := info.Size()
	if n > cur {
		// Grow with real zero blocks, then a full Sync: the allocation + new size must be durable
		// before a later in-region commit relies on it (else the per-commit data-only sync would have
		// to flush that metadata, defeating the durable-commit win — spec/design/pager.md §7).
		zeros := make([]byte, n-cur)
		if _, err := s.f.WriteAt(zeros, cur); err != nil {
			return ioError(err)
		}
		return s.syncGrowth()
	} else if n < cur {
		if err := s.f.Truncate(n); err != nil { // truncate; no barrier needed
			return ioError(err)
		}
	}
	return nil
}

func (s *fileBlockStore) close() error {
	return s.f.Close()
}

// skipsSync reports whether sync skips its durability barrier (fsync=off, api.md §2.1), so a
// compaction rewriting this store's file (api.md §2.6) applies the same setting.
func (s *fileBlockStore) skipsSync() bool { return s.noSync }

// syncSkipper is the optional blockStore extension a host implements when its sync can be turned off
// (the file host's fsync=off). A store without it always syncs.
type syncSkipper interface {
	skipsSync() bool
}

// closedBlockStore is the store a pager holds after compaction closed its file (spec/design/api.md
// §2.6): the database now lives in a replacement store, so any snapshot still bound to this pager
// fails closed with 58030 instead of reading pages of the old layout.
type closedBlockStore struct{}

func errStorageReplaced() error {
	return newError(IOError, "database storage was replaced by compaction; close and reopen the handle")
}

func (closedBlockStore) readAt(off int64, length int) ([]byte, error) {
	return nil, errStorageReplaced()
}

func (closedBlockStore) writeAt(off int64, p []byte) error { return errStorageReplaced() }

func (closedBlockStore) sync() error { return errStorageReplaced() }

func (closedBlockStore) size() (int64, error) { return 0, errStorageReplaced() }

func (closedBlockStore) setSize(n int64) error { return errStorageReplaced() }

func (closedBlockStore) close() error { return nil }

// memoryBlockStore is the pure in-memory storage host (bplus-reshape.md B3): a growable byte device
// with the same positioned-read/write and zero-fill growth semantics as a file host, but with no
// durability work to do. It is the block-device building block for both in-memory databases (B3) and,
// since the temp-blockstore slice, per-domain session-local TEMP-table stores (newTempStorage,
// spec/design/temp-tables.md §6) — each rides the same pager + packed-leaf read path, with
// within-session compaction reclaiming its copy-on-write orphans (a temp store is never reopened).
//
// The bytes are kept as blocks of the database's page size, and a stored block is never modified:
// writeAt installs a fresh block, so readAt returns a whole aligned block itself rather than a copy.
// A page read through the pager is therefore resident once, in the store, however many readers and
// cached leaves hold it, and a reader that still holds a page after its block is rewritten keeps
// the bytes it read. Growth appends block references; it never copies the image.
type memoryBlockStore struct {
	blockSize int
	// blocks holds each block, nil for one never written (it reads as zeros).
	blocks [][]byte
	n      int64
}

// memoryDefaultBlockSize is the block size of a store whose image names no valid page size; reads
// of another size are then assembled into a copy.
const memoryDefaultBlockSize = 4096

// newMemoryBlockStore copies image so the caller's buffer cannot observe later writes.
func newMemoryBlockStore(image []byte) *memoryBlockStore {
	s := &memoryBlockStore{blockSize: imageBlockSize(image)}
	if err := s.writeAt(0, image); err != nil {
		panic(err) // offset 0 is valid
	}
	return s
}

// newMemoryBlockStoreOwning builds a store over a fresh image the caller hands over and never
// touches again: its blocks are the image's own sub-slices.
func newMemoryBlockStoreOwning(image []byte) *memoryBlockStore {
	bs := imageBlockSize(image)
	s := &memoryBlockStore{blockSize: bs, n: int64(len(image))}
	for off := 0; off < len(image); off += bs {
		if off+bs <= len(image) {
			s.blocks = append(s.blocks, image[off:off+bs:off+bs])
		} else {
			last := make([]byte, bs)
			copy(last, image[off:])
			s.blocks = append(s.blocks, last)
		}
	}
	return s
}

// imageBlockSize is the page size an image's meta header names, else memoryDefaultBlockSize.
func imageBlockSize(image []byte) int {
	if len(image) >= 12 {
		if ps := int(binary.BigEndian.Uint32(image[8:12])); pageSizeValid(ps) {
			return ps
		}
	}
	return memoryDefaultBlockSize
}

func (s *memoryBlockStore) readAt(off int64, length int) ([]byte, error) {
	if off < 0 || length < 0 || off+int64(length) > s.n {
		return nil, ioError(io.ErrUnexpectedEOF)
	}
	bs := int64(s.blockSize)
	if length == s.blockSize && off%bs == 0 {
		if b := s.blocks[off/bs]; b != nil {
			return b, nil
		}
	}
	out := make([]byte, length)
	for done := 0; done < length; {
		at := off + int64(done)
		i, lo := at/bs, int(at%bs)
		n := min(s.blockSize-lo, length-done)
		if b := s.blocks[i]; b != nil {
			copy(out[done:done+n], b[lo:lo+n])
		}
		done += n
	}
	return out, nil
}

func (s *memoryBlockStore) writeAt(off int64, p []byte) error {
	if off < 0 {
		return ioError(errors.New("negative offset"))
	}
	if end := off + int64(len(p)); end > s.n {
		s.grow(end)
	}
	bs := int64(s.blockSize)
	for done := 0; done < len(p); {
		at := off + int64(done)
		i, lo := at/bs, int(at%bs)
		n := min(s.blockSize-lo, len(p)-done)
		// Never edit a stored block in place: a reader may hold it.
		b := make([]byte, s.blockSize)
		if n < s.blockSize && s.blocks[i] != nil {
			copy(b, s.blocks[i])
		}
		copy(b[lo:lo+n], p[done:done+n])
		s.blocks[i] = b
		done += n
	}
	return nil
}

// grow extends the store to n bytes of zeros.
func (s *memoryBlockStore) grow(n int64) {
	need := int((n + int64(s.blockSize) - 1) / int64(s.blockSize))
	for len(s.blocks) < need {
		s.blocks = append(s.blocks, nil)
	}
	s.n = n
}

func (s *memoryBlockStore) sync() error { return nil }

// retainsBlocks reports that readAt hands out the store's own blocks: a faulted leaf keeps the block
// as it is rather than a trimmed copy, which would double what the store already holds.
func (s *memoryBlockStore) retainsBlocks() bool { return true }

func (s *memoryBlockStore) size() (int64, error) { return s.n, nil }

func (s *memoryBlockStore) setSize(n int64) error {
	if n < 0 {
		return ioError(errors.New("negative size"))
	}
	if n >= s.n {
		s.grow(n)
		return nil
	}
	keep := int((n + int64(s.blockSize) - 1) / int64(s.blockSize))
	clear(s.blocks[keep:])
	s.blocks = s.blocks[:keep]
	// Bytes past the new end of a kept partial block must read as zeros after a later growth.
	if tail := int(n % int64(s.blockSize)); tail != 0 && s.blocks[keep-1] != nil {
		b := make([]byte, s.blockSize)
		copy(b, s.blocks[keep-1][:tail])
		s.blocks[keep-1] = b
	}
	s.n = n
	return nil
}

func (s *memoryBlockStore) close() error { return nil }

// scratchBlockStore is the SCRATCH storage host for a spilled session-local temp domain
// (spec/design/temp-tables.md §6): a private scratch file from the spill host (spillhost.go), never
// the database file. A temp domain is never reopened and has no durability barrier, so sync and the
// grow barrier are no-ops. Go has no destructor, so the owner must close it, which deletes the file:
// the session's temp domain is released on Session.Close (engine.releaseTempDomain).
type scratchBlockStore struct {
	file spillFile
}

// newScratchBlockStore creates an empty scratch file through the spill host — under the OS host,
// exclusive, private mode, unlinked at once (the external-sort spill file's creation rule, spill.md §6).
func newScratchBlockStore(spill spillHost) (*scratchBlockStore, error) {
	f, err := spill.create("temp")
	if err != nil {
		return nil, err
	}
	return &scratchBlockStore{file: f}, nil
}

func (s *scratchBlockStore) readAt(off int64, length int) ([]byte, error) {
	buf := make([]byte, length)
	if _, err := s.file.ReadAt(buf, off); err != nil {
		return nil, ioError(err)
	}
	return buf, nil
}

func (s *scratchBlockStore) writeAt(off int64, p []byte) error {
	if _, err := s.file.WriteAt(p, off); err != nil {
		return ioError(err)
	}
	return nil
}

func (s *scratchBlockStore) sync() error { return nil }

func (s *scratchBlockStore) size() (int64, error) {
	n, err := s.file.size()
	if err != nil {
		return 0, ioError(err)
	}
	return n, nil
}

// setSize grows (with zeros) or truncates; a scratch file has no durable-grow barrier.
func (s *scratchBlockStore) setSize(n int64) error {
	if err := s.file.truncate(n); err != nil {
		return ioError(err)
	}
	return nil
}

// close closes and deletes the scratch file. Idempotent.
func (s *scratchBlockStore) close() error { return s.file.close() }

func (s *scratchBlockStore) skipsSync() bool { return true }
