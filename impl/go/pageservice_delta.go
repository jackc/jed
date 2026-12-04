package jed

// The owner's validation of an incoming CommitDelta (spec/design/page-service.md §5.6;
// spec/pageservice/README.md §3.5). It is structural and cheap: it catches client bugs, not malice
// (page-service.md §13). Every check runs before the page it guards is written, so a rejected delta
// leaves only unreachable orphans — pages beyond the committed high-water or in the granted free list —
// and never touches a page any pinned snapshot or the fallback meta can reach.

import (
	"encoding/binary"
	"sort"
	"strconv"
)

// psDelta is one incoming CommitDelta after commit_begin passed: the decoded meta and manifest, and
// which listed pages have arrived.
type psDelta struct {
	txid uint64
	meta []byte
	m    meta
	// expected maps every index the manifest lists to the CRC-64 of its bytes.
	expected map[uint32]uint64
	received map[uint32]bool
	// manifest is the overflow chain, in chain order; it arrives whole in commit_begin.
	manifest []psIndexedPage
	// protected is every index the commit depends on (listed and manifest pages): the pager's
	// manifestProtected once the commit is published, so the owner's reload need not re-read them.
	protected map[uint32]bool
	// written is every index the delta writes, in ascending order: the invalidation window's entry.
	// A relaxed delta's carried pending pages are listed but not written, so they are not in it.
	written []uint32
	// encrypted: body pages are ciphertext, checked by their manifest identity alone (encrypted.md §6).
	encrypted bool
}

func errDelta(reason string) error {
	return newError(ProtocolViolation, "invalid commit delta: "+reason)
}

// psDeltaBase is the owner state a delta is checked against, fixed at begin_write.
type psDeltaBase struct {
	committedTxid uint64
	pageSize      uint32
	pageCount     uint32          // the committed high-water
	granted       map[uint32]bool // the reusable free pages when the reuse grant passed; nil otherwise
	// pending is the owner's pending set named in a relaxed write_begun (README.md §3.5): the delta's
	// cumulative manifest must list each with this digest, and none of them arrives in commit_pages.
	pending map[uint32]uint64
	// encrypted: the file is the encrypted variant — the inline manifest starts at 96, body pages are
	// ciphertext checked by their manifest identity alone, and the key block (pages 2–3) is never
	// written by a delta (spec/fileformat/encrypted.md §6, §14). codec is its page codec then.
	encrypted bool
	codec     *pageCodec
}

// legal reports whether a delta may write index: a body page beyond the committed high-water or a
// granted free page, below the new page count.
func (b psDeltaBase) legal(index, newPageCount uint32) bool {
	first := uint32(2)
	if b.encrypted {
		first = firstBodyEncrypted
	}
	return index >= first && index < newPageCount && (index >= b.pageCount || b.granted[index])
}

// beginDelta runs the checks before any page is written (README.md §3.5 check A): the meta, then the
// manifest chain and every listed index.
func beginDelta(base psDeltaBase, cb psCommitBegin) (*psDelta, error) {
	if cb.txid != base.committedTxid+1 {
		return nil, errDelta("txid " + strconv.FormatUint(cb.txid, 10) + " does not follow the committed txid " + strconv.FormatUint(base.committedTxid, 10))
	}
	if len(cb.meta) != int(base.pageSize) {
		return nil, errDelta("the meta page has the wrong size")
	}
	m, ok := parseMeta(cb.meta)
	if !ok {
		return nil, errDelta("the meta page does not parse")
	}
	// The variant is the file's, never the delta's to choose (README.md §3.5): a meta of the other one
	// would be written to its slot as it stands, and the next open would find a file whose newest
	// generation names a layout its pages do not have.
	if (m.suite != 0) != base.encrypted {
		return nil, errDelta("the meta page names another file variant")
	}
	if m.txid != cb.txid {
		return nil, errDelta("the meta page names another txid")
	}
	if m.pageCount < base.pageCount {
		return nil, errDelta("the page count shrinks")
	}
	if m.dirtyCount == 0 {
		return nil, errDelta("the manifest lists no page")
	}
	ps := int(base.pageSize)
	d := &psDelta{
		txid:      cb.txid,
		meta:      append([]byte(nil), cb.meta...),
		m:         m,
		expected:  make(map[uint32]uint64, m.dirtyCount),
		received:  make(map[uint32]bool, m.dirtyCount),
		protected: make(map[uint32]bool, int(m.dirtyCount)+len(cb.manifestPages)),
		encrypted: base.encrypted,
	}
	if len(cb.manifestPages) != int(m.manifestPages) {
		return nil, errDelta("commit_begin carries the wrong number of manifest pages")
	}
	last := uint32(1)
	listed, carried := uint32(0), 0
	size := manifestEntrySize
	list := func(entries []byte, count uint32) error {
		for i := uint32(0); i < count; i++ {
			e := entries[int(i)*size:]
			index := binary.BigEndian.Uint32(e)
			if index <= last {
				return errDelta("manifest indices are not strictly ascending")
			}
			if digest, ok := base.pending[index]; ok {
				// A page an earlier commit of the batch wrote: listed, never sent again.
				if entryDigest(e) != digest {
					return errDelta("pending page " + strconv.FormatUint(uint64(index), 10) + " is listed with another digest")
				}
				last = index
				d.protected[index] = true
				listed++
				carried++
				continue
			}
			if !base.legal(index, m.pageCount) {
				return errDelta("page " + strconv.FormatUint(uint64(index), 10) + " is neither beyond the high-water nor a granted free page")
			}
			last = index
			d.expected[index] = entryDigest(e)
			d.protected[index] = true
			listed++
		}
		return nil
	}
	pcap := capOf(uint32(ps), base.encrypted)
	inlineAt, inlineEnd := manifestInlineAreaOf(cb.meta, pcap)
	if err := list(cb.meta[inlineAt:], min(m.dirtyCount, uint32((inlineEnd-inlineAt)/size))); err != nil {
		return nil, err
	}
	id := m.manifestHead
	chainCRC := uint64(0)
	for ordinal, pg := range cb.manifestPages {
		if pg.index != id || !base.legal(id, m.pageCount) || d.protected[id] {
			return nil, errDelta("the manifest chain names an illegal page")
		}
		block := pg.page
		parsed, err := parsePage(block)
		count := min(m.dirtyCount-listed, uint32(manifestOverflowCapacity(ps)))
		if err != nil || pageCRC(block) != binary.BigEndian.Uint32(block[12:16]) || parsed.pageType != pageManifest ||
			!manifestPageHeaderOK(block, m.txid) || parsed.itemCount != count || binary.BigEndian.Uint64(block[16:24]) != m.txid ||
			binary.BigEndian.Uint32(block[24:28]) != uint32(ordinal) || !zeroBytes(block[28:32]) || !zeroBytes(block[32+size*int(count):]) {
			return nil, errDelta("a manifest page is malformed")
		}
		var index [4]byte
		binary.BigEndian.PutUint32(index[:], id)
		chainCRC = chainDigest(chainCRC, index[:])
		chainCRC = chainDigest(chainCRC, block)
		d.protected[id] = true
		if err := list(block[32:], count); err != nil {
			return nil, err
		}
		d.manifest = append(d.manifest, psIndexedPage{index: id, page: append([]byte(nil), block...)})
		id = parsed.nextPage
	}
	if id != 0 || chainCRC != m.manifestCRC {
		return nil, errDelta("the manifest chain does not match the meta")
	}
	// The catalog root need not be listed: a commit that changes no catalog entry does not write it
	// (spec/pageservice/README.md §3.5, format v56).
	if listed != m.dirtyCount {
		return nil, errDelta("the manifest does not cover the dirty pages the meta counts")
	}
	if carried != len(base.pending) {
		return nil, errDelta("the manifest does not list the owner's pending pages")
	}
	for index := range d.protected {
		if _, ok := base.pending[index]; !ok {
			d.written = append(d.written, index)
		}
	}
	sortUint32s(d.written)
	return d, nil
}

// manifestChain is the delta's manifest-overflow chain as the meta tag covers it (encrypted.md §6).
func (d *psDelta) manifestChain() []dirtyPage {
	chain := make([]dirtyPage, len(d.manifest))
	for i, pg := range d.manifest {
		chain[i] = dirtyPage{index: pg.index, bytes: pg.page}
	}
	return chain
}

// checkMeta checks an encrypted delta's meta against the database key before any page is written
// (spec/fileformat/encrypted.md §14): a client cannot know the slot the owner writes, so the meta must
// authenticate under one of the two slot indices; otherwise the delta is a client bug (08P01) rather
// than XX001 at the next open.
func (d *psDelta) checkMeta(codec *pageCodec) error {
	if codec == nil {
		return nil
	}
	chain := d.manifestChain()
	if codec.verifyMeta(0, d.meta, chain) == nil || codec.verifyMeta(1, d.meta, chain) == nil {
		return nil
	}
	return errDelta("the meta does not authenticate under the database key")
}

// checkPage runs check B before one body page is written: it is listed, not yet received, matches
// its manifest identity, and (plaintext) carries this commit's stamp (manifest-crc32.md §2.1): every
// page a delta sends is written by the delta's own commit, so the stamp is an exact equality, as for a
// manifest page. A relaxed delta's carried pages, stamped by earlier commits, are never sent.
func (d *psDelta) checkPage(pg psIndexedPage) error {
	crc, ok := d.expected[pg.index]
	if !ok {
		return errDelta("page " + strconv.FormatUint(uint64(pg.index), 10) + " is not listed in the manifest")
	}
	if d.received[pg.index] {
		return errDelta("page " + strconv.FormatUint(uint64(pg.index), 10) + " arrived twice")
	}
	b := pg.page
	plainOK := d.encrypted || (b[0] >= 1 && b[0] <= 7 && pageCRC(b) == binary.BigEndian.Uint32(b[12:16]))
	if len(b) != len(d.meta) || !plainOK || pageDigest(b, d.encrypted) != crc {
		return errDelta("page " + strconv.FormatUint(uint64(pg.index), 10) + " does not match its manifest identity")
	}
	if !d.encrypted && binary.BigEndian.Uint16(b[2:4]) != stampOf(d.txid) {
		return errDelta("page " + strconv.FormatUint(uint64(pg.index), 10) + " does not carry its commit's stamp")
	}
	d.received[pg.index] = true
	return nil
}

// own is the delta's own listed body pages with their digests: what a relaxed commit adds to the
// owner's pending set (validated-cow.md §4).
func (d *psDelta) own() []manifestEntry {
	entries := make([]manifestEntry, 0, len(d.expected))
	for index, digest := range d.expected {
		entries = append(entries, manifestEntry{index: index, digest: digest})
	}
	return entries
}

// complete runs check C at commit_end: every listed page arrived.
func (d *psDelta) complete() error {
	if len(d.received) != len(d.expected) {
		return errDelta("commit_end before every listed page arrived")
	}
	return nil
}

func sortUint32s(v []uint32) { sort.Slice(v, func(i, j int) bool { return v[i] < v[j] }) }
