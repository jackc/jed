package jed

// Block-device pager — the host-independent storage policy (spec/design/pager.md) above the
// blockStore host seam (spec/design/hosts.md §3). It composes a blockStore kept open for the handle's
// life, expressing the rest of the core's page-level operations (readBlock/writeBlock/reserve/sync)
// over the host's byte device — converting a page index to a byte offset (index × pageSize), owning
// the 1 MiB preallocation chunk, and deciding which durability barrier each step needs. The host (the
// file backing, fileBlockStore in blockstore.go) is the only per-platform code below; everything here
// is identical across hosts (hosts.md §1).
//
// The whole-image load and the commit route through readBlock/writeBlock; the bounded buffer pool +
// lazy node loading that make the resident set bounded (P6.4b) read through this same readBlock. The
// fault-injection seam (spec/design/storage.md §7) lives here, not in the host — it tests the commit
// recipe, which is host-independent (hosts.md §3).

import "encoding/binary"

// preallocChunkBytes is the MAXIMUM file-growth step — ~1 MiB worth of pages. The file grows
// geometrically (≈doubling its current size — reserve), so a small database's file stays proportional
// to its data instead of jumping to a fixed 1 MiB; this caps a step so a large database never
// over-reserves more than ~1 MiB of slack. Real, durably-allocated zero blocks let a steady-state
// commit write its body into already-allocated space, so the per-commit fdatasync (pager.sync) carries
// no ext4 metadata-journaling for a file-size change — the durable-commit win (spec/design/pager.md §7,
// TODO.md). Each allocating fsync (pager.reserve) amortizes across the pages it reserves.
const preallocChunkBytes = 1024 * 1024

// preallocFloorBytes is the MINIMUM file-growth step — 16 KiB worth of pages. It floors the geometric
// growth so a fresh load does not fsync every page or two while the file is still tiny; above it the
// doubling does the amortizing. Denominated in bytes (not pages) so it scales with pageSize like the
// cap — at a 64 KiB page size it bottoms out at a single page, at 256 B it is 64 pages, reserving the
// same ~16 KiB either way.
const preallocFloorBytes = 16 * 1024

// preallocChunkPages is the preallocation CAP in pages for a file of pageSize bytes: max(1,
// 1 MiB / pageSize).
func preallocChunkPages(pageSize uint32) uint32 {
	if pageSize == 0 {
		pageSize = 1
	}
	if c := uint32(preallocChunkBytes) / pageSize; c > 0 {
		return c
	}
	return 1
}

// preallocFloorPages is the preallocation FLOOR in pages for a file of pageSize bytes: max(1,
// 16 KiB / pageSize). Always ≤ preallocChunkPages (16 KiB ≤ 1 MiB), so reserve's clamp is well-formed.
func preallocFloorPages(pageSize uint32) uint32 {
	if pageSize == 0 {
		pageSize = 1
	}
	if f := uint32(preallocFloorBytes) / pageSize; f > 0 {
		return f
	}
	return 1
}

// pager is a block device: fixed-size pages addressed by index, over a blockStore host kept open for
// the handle's life. One page at a time (storage.md §2); the demand-paging buffer pool (P6.4b) faults
// pages in through readBlock.
type pager struct {
	store    blockStore
	pageSize uint32
	// allocatedPages is the number of pages physically allocated on disk — the file length in pages,
	// which the chunked preallocation (reserve) runs ahead of the committed high-water. A commit whose
	// pages all fall below this never grows the file (storage.md §9). Distinct from the committed
	// logical pageCount the meta records: the slack pages in [pageCount, allocatedPages) are
	// unreferenced trailing zeros (no byte-contract impact — past the high-water).
	allocatedPages uint32
	// fault is the armed one-shot commit fault — the fault-injection seam (spec/design/storage.md §7),
	// nil unless a test armed one with armFault. Production never arms one, so the checks in
	// writeBlock/sync are a single nil branch. Not a §8 byte contract: like the buffer pool (pager.md
	// §3), the seam is per-core internal machinery; the cross-core contract is the recovery outcome.
	fault *commitFault
	// bodyWrites/syncs count body-page writes (index ≥ 2) and sync() calls since the fault was armed,
	// driving faultBodyWrite / faultSync respectively.
	bodyWrites        uint32
	syncs             uint32
	validatedMeta     []byte
	manifestProtected map[uint32]bool
	recoverySync      bool
	// trustMeta is set on a page client's pager: the owner validated the meta it serves (or wrote it),
	// so the client adopts it without re-reading its manifest pages (page-service.md §5.3).
	trustMeta        bool
	commitInProgress bool
	poisoned         bool
	// Batched durability (validated-cow.md §4). floorSlot is the meta slot holding the newest durable
	// meta; every commit writes the other one. pending is the CRC-64 digest of every body page (never a
	// meta or manifest page) written by a commit after the floor — what a pending commit's manifest
	// lists besides its own pages. Empty under synchronous = on.
	floorSlot uint32
	pending   map[uint32]uint64
	// shrinkPending is set when a commit of the current batch lowered the high-water (format.md *Trailing
	// truncation*) and the file has not been shortened yet: the shrink waits for the barrier that makes
	// the newest generation durable. shrinkPages is that newest generation's high-water.
	shrinkPending bool
	shrinkPages   uint32
	// codec is the encrypted variant's page codec (spec/fileformat/encrypted.md), set when the file is
	// unlocked or created encrypted; nil for a plaintext file. Slot selection authenticates an
	// encrypted meta with it, and its smaller inline manifest moves the relaxed batch cap.
	codec *pageCodec
}

// faultPoint selects a point in the commit write sequence at which the fault-injection seam
// (spec/design/storage.md §7) simulates a crash. Pages 0/1 are always the meta slots and every
// body/catalog page is ≥ 2 (format.md), so faultMetaWrite is identified by the page index, never by
// counting body pages. Testing only.
type faultPoint int

const (
	faultBodyWrite faultPoint = iota // the nth write to a body page (index ≥ 2), before publication
	faultMetaWrite                   // the meta-slot write (index < 2): the publish, after the body and manifest writes
	faultSync                        // the nth sync() since arming (final commit or adopted-generation barrier)
)

// commitFault is a one-shot crash/tear the pager simulates at a chosen commit point (storage.md §7).
// Testing only.
type commitFault struct {
	point faultPoint
	n     uint32 // for faultBodyWrite/faultSync: the 1-based ordinal; ignored for faultMetaWrite
	// tearBytes, for a write point, is the count of leading page bytes to write before failing (a torn
	// page); a negative value means write nothing (a clean crash before the page lands). Ignored for
	// faultSync.
	tearBytes int
}

// armFault arms a one-shot commit fault (the fault-injection seam, spec/design/storage.md §7) and
// resets the since-arm counters, so the next commit's body-write / meta-write / sync sequence triggers
// it. The fault auto-disarms when it fires. Testing only.
func (p *pager) armFault(f commitFault) {
	p.fault = &f
	p.bodyWrites = 0
	p.syncs = 0
}

// pagerFromStore adopts an already-open store as the byte backing, reading the page size from its
// meta header (offset 8, format.md). The host layer (file.go) opens the host — mapping a missing
// path to 58P01 — and hands it here wrapped in a blockStore. A store smaller than a meta header, or a
// zero page size, is XX001.
func pagerFromStore(store blockStore) (*pager, error) {
	size, err := store.size()
	if err != nil {
		return nil, err
	}
	if size < 12 {
		return nil, newError(DataCorrupted, "database file smaller than a meta header")
	}
	header, err := store.readAt(0, 12)
	if err != nil {
		return nil, err
	}
	pageSize := binary.BigEndian.Uint32(header[8:12])
	if !pageSizeValid(int(pageSize)) {
		return nil, newError(DataCorrupted, "invalid page size in meta header")
	}
	// The allocation high-water is the current file length in pages — already past the committed
	// pageCount if a prior session preallocated slack (reused for free on this session's growth).
	return &pager{
		store:          store,
		pageSize:       pageSize,
		allocatedPages: uint32(size / int64(pageSize)),
	}, nil
}

// readBlock reads one page (block index) — random access, the demand-paging read path (P6.4b).
// Converts the page index to a byte offset for the host's readAt.
func (p *pager) readBlock(index uint32) ([]byte, error) {
	return p.store.readAt(int64(index)*int64(p.pageSize), int(p.pageSize))
}

// readRun fills the scan's reusable scratch space with adjacent pages.
// Only ordinary local files opt in. A failed hint falls back to readBlock.
func (p *pager) readRun(first uint32, buf []byte) bool {
	file, ok := p.store.(*fileBlockStore)
	return ok && file.readInto(int64(first)*int64(p.pageSize), buf) == nil
}

// readBlocks reads several pages in one store request when the store batches reads (a page client,
// spec/design/page-service.md §5.3), page by page otherwise.
func (p *pager) readBlocks(indices []uint32) ([][]byte, error) {
	if batch, ok := p.store.(batchReader); ok && batch.batchesReads() {
		return batch.readPages(indices)
	}
	out := make([][]byte, len(indices))
	for i, index := range indices {
		block, err := p.readBlock(index)
		if err != nil {
			return nil, err
		}
		out[i] = block
	}
	return out, nil
}

// batchesReads reports whether the store fetches several pages in one request.
func (p *pager) batchesReads() bool {
	batch, ok := p.store.(batchReader)
	return ok && batch.batchesReads()
}

// refreshAllocatedPages reconciles the physical high-water after a foreign process appended.
func (p *pager) refreshAllocatedPages() error {
	size, err := p.store.size()
	if err != nil {
		return err
	}
	pages := uint32(size / int64(p.pageSize))
	if pages > p.allocatedPages {
		p.allocatedPages = pages
	}
	return nil
}

// writeBlock writes one page (bytes) at block index. Overwrites in place — persist always reserves
// the high-water first, so the target is already-allocated space (a reused free page, or a
// preallocated slot past the old high-water). bytes is one page wide.
func (p *pager) writeBlock(index uint32, bytes []byte) (err error) {
	if p.poisoned {
		return newError(IOError, "database writer requires reopen after failed commit")
	}
	defer func() {
		if err != nil {
			p.poisoned = true
		}
	}()
	if err := p.faultOnWrite(index, bytes); err != nil {
		return err
	}
	return p.store.writeAt(int64(index)*int64(p.pageSize), bytes)
}

// faultOnWrite is the fault-injection seam's write hook (spec/design/storage.md §7): nil-fault → no-op
// (zero production cost). If an armed fault targets this write it optionally performs a torn partial
// write, then disarms and returns an injected-crash error so persist aborts mid-commit.
func (p *pager) faultOnWrite(index uint32, bytes []byte) error {
	if p.fault == nil {
		return nil
	}
	f := p.fault
	hit := false
	switch f.point {
	case faultMetaWrite:
		hit = index < 2
	case faultBodyWrite:
		if index >= 2 {
			p.bodyWrites++
			hit = p.bodyWrites == f.n
		}
	}
	if !hit {
		return nil
	}
	p.fault = nil // one-shot
	if f.tearBytes >= 0 {
		k := f.tearBytes
		if k > len(bytes) {
			k = len(bytes)
		}
		if err := p.store.writeAt(int64(index)*int64(p.pageSize), bytes[:k]); err != nil {
			return err
		}
	}
	return injectedCrash()
}

// reserve ensures the file has at least minPages physically-allocated pages, growing it GEOMETRICALLY
// when short: each step adds the current size (≈doubling), floored at preallocFloorPages and capped at
// preallocChunkPages (1 MiB), of real, durably-allocated zero blocks. So a small database's file stays
// proportional to its data (no fixed 1 MiB minimum) while a large one still grows in 1 MiB chunks — the
// physical size stays bounded by ≈2× the committed high-water. persist calls it before each commit's
// body write with the new committed high-water, so that write — and almost every commit's — lands
// entirely in already-allocated space and its fdatasync (pager.sync) pays no metadata journaling
// (spec/design/pager.md §7). The growth itself is a full fsync (f.Sync): the block allocation + the new
// file size must be durable before commits rely on writing into the region (else the body fdatasync
// would have to flush that metadata, defeating the point). Crash-safe: the preallocated pages are
// unreferenced zeros past the committed pageCount, so a crash before the next commit publishes simply
// ignores them. The preallocation policy is host-independent and stays here; the durable grow itself —
// real zero blocks + a full fsync — is the host's setSize, the metadata barrier (hosts.md §2.1/§3).
func (p *pager) reserve(minPages uint32) (err error) {
	if p.poisoned {
		return newError(IOError, "database writer requires reopen after failed commit")
	}
	defer func() {
		if err != nil {
			p.poisoned = true
		}
	}()
	if minPages <= p.allocatedPages {
		return nil
	}
	floor := preallocFloorPages(p.pageSize)
	chunk := preallocChunkPages(p.pageSize)
	target := p.allocatedPages
	for target < minPages {
		step := target
		if step < floor {
			step = floor
		} else if step > chunk {
			step = chunk
		}
		if target > ^uint32(0)-step { // saturate rather than wrap at the u32 page ceiling
			target = ^uint32(0)
			break
		}
		target += step
	}
	if err := p.store.setSize(int64(target) * int64(p.pageSize)); err != nil {
		return err
	}
	p.allocatedPages = target
	return nil
}

// trimSlack shortens the file after a commit lowered the committed high-water to pageCount (format.md
// *Trailing truncation*): a file longer than pageCount plus one growth step — the step reserve would
// add growing from pageCount — is cut to exactly that, so the next growth after a shrink is already
// allocated (pager.md §7). Best effort: the commit is already durable, so a failed shrink leaves the
// file longer and the allocation high-water unchanged, which is harmless. Shrinking needs no barrier
// (hosts.md §2.1).
func (p *pager) trimSlack(pageCount uint32) {
	target := pageCount + growthStep(pageCount, p.pageSize)
	if target < pageCount { // saturate at the u32 page ceiling
		target = ^uint32(0)
	}
	if p.allocatedPages <= target {
		return
	}
	if err := p.store.setSize(int64(target) * int64(p.pageSize)); err == nil {
		p.allocatedPages = target
	}
}

// settleTruncation records the high-water pageCount a commit published. lowered is whether the commit
// lowered it (trailing truncation); durable is whether the commit's barrier ran. The file is shortened
// only after a barrier that covers the newest generation: at once for a durable commit, at the next
// flush for a relaxed one (validated-cow.md §4), so a shrink never reaches the disk while a batch is
// pending and the floor still needs the pages above the new high-water.
func (p *pager) settleTruncation(pageCount uint32, lowered, durable bool) {
	p.shrinkPending = p.shrinkPending || lowered
	p.shrinkPages = pageCount
	if durable {
		p.shrinkAfterBarrier()
	}
}

// noteClientCommit records the high-water of a page client's commit this owner published
// (page-service.md §6). A client commit never lowers the high-water, so it never sets a shrink, but it
// is now the newest generation: a shrink an owner commit deferred targets its high-water, so the flush
// that performs it never cuts the pages the client commit grew the file by (format.md *Trailing
// truncation*).
func (p *pager) noteClientCommit(pageCount uint32) {
	p.shrinkPages = pageCount
}

// shrinkAfterBarrier shortens the file to the newest generation's high-water plus one growth step
// when a commit since the last barrier lowered it. Called right after a successful barrier.
func (p *pager) shrinkAfterBarrier() {
	if p.shrinkPending {
		p.shrinkPending = false
		p.trimSlack(p.shrinkPages)
	}
}

// growthStep is the pages reserve adds in one step growing from pages: the current size, floored at
// preallocFloorPages and capped at preallocChunkPages (pager.md §7).
func growthStep(pages, pageSize uint32) uint32 {
	return min(max(pages, preallocFloorPages(pageSize)), preallocChunkPages(pageSize))
}

// sync requests durable completion of all prior writes. A validated-COW commit
// uses one final barrier; an adopted descriptor gets one additional barrier
// before the first new writer, since readable OS-cache bytes may not be durable.
func (p *pager) sync() (err error) {
	if p.poisoned {
		return newError(IOError, "database writer requires reopen after failed commit")
	}
	defer func() {
		if err != nil {
			p.poisoned = true
		}
	}()
	if p.fault != nil && p.fault.point == faultSync {
		p.syncs++
		if p.syncs == p.fault.n {
			p.fault = nil // one-shot
			return injectedCrash()
		}
	}
	return p.store.sync()
}

// injectedCrash is the error an armed fault returns to abort persist mid-commit — a simulated crash,
// reported as an ordinary I/O failure so the commit path rolls back exactly as a real write error
// would (spec/design/storage.md §7). Testing only.
func injectedCrash() error {
	return newError(IOError, "injected commit crash (fault injection)")
}

// swapStore replaces the byte backing, returning the old one (compaction, spec/design/api.md §2.6):
// the caller closes a file before renaming its replacement over it by swapping in a closedBlockStore,
// and swaps the reopened old file back if the rename fails.
func (p *pager) swapStore(store blockStore) blockStore {
	old := p.store
	p.store = store
	return old
}

// migrateStore moves the store's bytes into store and adopts it, closing the old backing — a
// session-local temp domain spilling from its in-RAM store to a scratch file (spec/design/temp-tables.md
// §6). The page layout is unchanged byte for byte, so every page id stays valid. Copies in bounded 1 MiB
// chunks; on an error the old store stays in place, untouched, and the new one is closed.
func (p *pager) migrateStore(store blockStore) error {
	const chunk = 1 << 20
	size, err := p.store.size()
	if err == nil {
		for off := int64(0); off < size; {
			n := min(size-off, chunk)
			var bytes []byte
			if bytes, err = p.store.readAt(off, int(n)); err != nil {
				break
			}
			if err = store.writeAt(off, bytes); err != nil {
				break
			}
			off += n
		}
	}
	if err != nil {
		_ = store.close()
		return err
	}
	old := p.store
	p.store = store
	_ = old.close()
	return nil
}

// skipsSync reports whether the backing skips its durability barrier (fsync=off).
func (p *pager) skipsSync() bool {
	s, ok := p.store.(syncSkipper)
	return ok && s.skipsSync()
}

// poison refuses every later commit: the storage this pager reads is gone or unknown, so the handle
// must be closed and reopened (a failed compaction after its rename, api.md §2.6).
func (p *pager) poison() {
	p.poisoned = true
}

// close releases the backing store (Engine.Close).
func (p *pager) close() error {
	return p.store.close()
}
