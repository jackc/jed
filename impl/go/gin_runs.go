package jed

import (
	"bytes"
	"encoding/binary"
	"math/bits"
	"slices"
	"sort"
)

// GIN posting runs (spec/design/gin.md §4.5, format_version 93). Mirrors impl/rust/src/gin_runs.rs.
//
// A GIN entry tree stores each term's posting list as runs: one record key holds the term, the run's
// last (largest) storage key, then its earlier keys encoded as gaps or front-coded, then the trailer.
// The record keys of one term sort by their last storage key, so the run that holds — or would hold —
// a storage key k is the first record at or after term ‖ k, and every term's runs are the prefix range
// [term, successor(term)). A from-scratch build packs each posting list greedily, and maintenance
// edits one run at a time by the rules below, so the same statements produce the same records in
// every core.

const (
	// A singleton with a long term or key may exceed this limit.
	ginRunMaxBytes = 64
	ginGapFlag     = 0x8000
	// Even an empty term needs an eight-byte maximum and two-byte trailer.
	// Every additional posting costs at least one byte.
	ginRunMaxKeys = 1 + ginRunMaxBytes - 8 - 2
)

func ginRunCorrupt() error { return newError(DataCorrupted, "a GIN posting run is malformed") }

// The trailer covers only the body. A nonempty body always belongs to a
// bounded run. A gap body must encode at least one difference.
func ginRunHeader(run []byte) (end int, gaps bool, ok bool) {
	n := len(run)
	if n < 3 {
		return 0, false, false
	}
	trailer := binary.BigEndian.Uint16(run[n-2:])
	gaps = trailer&ginGapFlag != 0
	size := int(trailer &^ ginGapFlag)
	end = n - 2 - size
	if size == 0 {
		return end, gaps, !gaps
	}
	return end, gaps, end > 0 && n <= ginRunMaxBytes
}

// Structural readers know that stored terms are nonempty but do not
// know their exact length. Gap runs always carry an eight-byte maximum.
func ginStoredHeader(run []byte) (end int, gaps bool, err error) {
	end, gaps, ok := ginRunHeader(run)
	if !ok || end < 2 || gaps && end < 9 {
		return 0, false, ginRunCorrupt()
	}
	return end, gaps, nil
}

func ginUseGaps(keys [][]byte) bool {
	if len(keys) < 2 {
		return false
	}
	for _, k := range keys {
		if len(k) != 8 {
			return false
		}
	}
	return true
}

func ginSharedPrefix(a, b []byte) int {
	if len(a) == 8 && len(b) == 8 {
		return bits.LeadingZeros64(binary.BigEndian.Uint64(a)^binary.BigEndian.Uint64(b)) / 8
	}
	n := 0
	for n < len(a) && n < len(b) && a[n] == b[n] {
		n++
	}
	return n
}

// ginEncodeRun encodes ascending, distinct storage keys. The maximum
// stays in full for lookups and leaf separators. Eight-byte keys are
// big-endian words in byte order, regardless of the storage key's type.
func ginEncodeRun(term []byte, keys [][]byte) []byte {
	last := keys[len(keys)-1]
	// Oversized trial encodings can spill before the run is split.
	var buf [ginRunMaxBytes]byte
	body := buf[:0]
	var flag uint16
	if ginUseGaps(keys) {
		flag = ginGapFlag
		word := binary.BigEndian.Uint64(last)
		for i := len(keys) - 2; i >= 0; i-- {
			prev := binary.BigEndian.Uint64(keys[i])
			body = binary.AppendUvarint(body, word-prev)
			word = prev
		}
	} else {
		prev := last
		for _, k := range keys[:len(keys)-1] {
			shared := ginSharedPrefix(prev, k)
			body = binary.AppendUvarint(body, uint64(shared))
			body = binary.AppendUvarint(body, uint64(len(k)-shared))
			body = append(body, k[shared:]...)
			prev = k
		}
	}
	out := make([]byte, 0, len(term)+len(last)+len(body)+2)
	out = append(out, term...)
	out = append(out, last...)
	out = append(out, body...)
	return binary.BigEndian.AppendUint16(out, flag|uint16(len(body)))
}

// ginDecodeRun is the ascending storage keys of a run key whose term is termLen bytes long. A
// malformed run is XX001.
func ginDecodeRun(termLen int, run []byte) ([][]byte, error) {
	var d ginRunDecoder
	return d.appendRun(nil, termLen, run)
}

// Postings read together share backing bytes. The decoder can reset its
// scratch between probes once no decoded key is retained.
type ginRunDecoder struct {
	buf []byte
}

// The common gaps fit in one or two bytes. Longer gaps use the full
// unsigned decoder. A zero final byte is either zero or nonminimal.
func ginReadGap(body []byte) (uint64, int) {
	if body[0] < 128 {
		return uint64(body[0]), 1
	}
	if len(body) >= 2 && body[1] < 128 {
		return uint64(body[0]&127) | uint64(body[1])<<7, 2
	}
	return binary.Uvarint(body)
}

func (d *ginRunDecoder) appendRun(keys [][]byte, termLen int, run []byte) ([][]byte, error) {
	end, gaps, ok := ginRunHeader(run)
	if !ok || termLen < 0 || end <= termLen {
		return nil, ginRunCorrupt()
	}
	last := run[termLen:end]
	body := run[end : len(run)-2]
	start := len(keys)
	if gaps {
		if len(last) != 8 {
			return nil, ginRunCorrupt()
		}
		// One gap consumes at least one byte. Reserve once per run
		// so a dense posting list can grow without a series of small copies.
		count := len(body) + 1
		keys = slices.Grow(keys, count)
		d.buf = slices.Grow(d.buf, count*8)
		word := binary.BigEndian.Uint64(last)
		keys = append(keys, d.copyKey(nil, last))
		for len(body) > 0 {
			delta, n := ginReadGap(body)
			// Only the shortest positive encoding is legal. Check before
			// subtracting, including a possible tenth byte at the uint64 limit.
			if n <= 0 || body[n-1] == 0 || delta > word {
				return nil, ginRunCorrupt()
			}
			word -= delta
			pos := len(d.buf)
			d.buf = binary.BigEndian.AppendUint64(d.buf, word)
			keys = append(keys, d.buf[pos:pos+8:pos+8])
			body = body[n:]
		}
		slices.Reverse(keys[start:])
		return keys, nil
	}
	prev := last
	for len(body) > 0 {
		// Both lengths in a bounded front-coded run are single-byte varints.
		if len(body) < 2 {
			return nil, ginRunCorrupt()
		}
		shared, suffix := int(body[0]), int(body[1])
		if shared > len(prev) || 2+suffix > len(body) || shared+suffix == 0 {
			return nil, ginRunCorrupt()
		}
		if suffix > 0 && shared < len(prev) && prev[shared] == body[2] {
			return nil, ginRunCorrupt()
		}
		key := d.copyKey(prev[:shared], body[2:2+suffix])
		body = body[2+suffix:]
		if len(keys) > start && bytes.Compare(prev, key) >= 0 {
			return nil, ginRunCorrupt()
		}
		keys = append(keys, key)
		prev = key
	}
	if len(keys) > start && bytes.Compare(prev, last) >= 0 {
		return nil, ginRunCorrupt()
	}
	keys = append(keys, d.copyKey(nil, last))
	if ginUseGaps(keys[start:]) {
		return nil, ginRunCorrupt()
	}
	return keys, nil
}

func (d *ginRunDecoder) copyKey(prefix, suffix []byte) []byte {
	start := len(d.buf)
	d.buf = append(d.buf, prefix...)
	d.buf = append(d.buf, suffix...)
	return d.buf[start:len(d.buf):len(d.buf)]
}

// Reuse one run's scratch across edits. Leave one slot for an insertion
// before splitting. Long keys use the decoder's ordinary append fallback.
type ginRunScratch struct {
	buf   [8 * ginRunMaxKeys]byte
	slots [ginRunMaxKeys + 1][]byte
}

func (s *ginRunScratch) decode(termLen int, run []byte) ([][]byte, error) {
	d := ginRunDecoder{buf: s.buf[:0]}
	return d.appendRun(s.slots[:0], termLen, run)
}

// Keep front-coded sizes even while building a gap run. Appending a
// different-width key switches the entire candidate to front coding.
// The front-coded body for [a,b,...,z] starts with a relative to z, then
// adjacent deltas up to (but excluding) z.
type ginRunSizer struct {
	adjacent int
	gaps     int
	mixed    bool
}

func ginGapSize(a, b []byte) int {
	delta := binary.BigEndian.Uint64(b) - binary.BigEndian.Uint64(a)
	return (bits.Len64(delta) + 6) / 7
}

func (s *ginRunSizer) addDelta(a, b []byte) {
	s.adjacent += 2 + len(b) - ginSharedPrefix(a, b)
	if len(a) == 8 && len(b) == 8 {
		s.gaps += ginGapSize(a, b)
	} else {
		s.mixed = true
	}
}

func (s *ginRunSizer) tryAppend(termLen int, keys [][]byte, next []byte) bool {
	if len(keys) == 0 {
		return true // even an oversized singleton
	}
	if termLen+len(next)+2 > ginRunMaxBytes || len(keys[0]) > ginRunMaxBytes {
		return false
	}
	last := keys[len(keys)-1]
	candidate := *s
	candidate.addDelta(last, next)
	body := candidate.gaps
	if candidate.mixed {
		body = 2 + len(keys[0]) - ginSharedPrefix(next, keys[0]) + s.adjacent
	}
	if termLen+len(next)+body+2 > ginRunMaxBytes {
		return false
	}
	*s = candidate
	return true
}

// ginPackRuns is the runs of term over ascending, distinct keys, packed greedily: a run takes each
// next key while its key stays within ginRunMaxBytes (a from-scratch build, gin.md §4.5).
func ginPackRuns(term []byte, keys [][]byte) [][]byte {
	var runs [][]byte
	for start := 0; start < len(keys); {
		end := start + 1
		var size ginRunSizer
		for end < len(keys) && size.tryAppend(len(term), keys[start:end], keys[end]) {
			end++
		}
		runs = append(runs, ginEncodeRun(term, keys[start:end]))
		start = end
	}
	return runs
}

// ginSplitRuns is the runs of a run's key list after an edit: one run when it fits, else the first
// ceil(n/2) keys and the rest, each split again the same way until it fits or holds one key.
func ginSplitRuns(term []byte, keys [][]byte, out [][]byte) [][]byte {
	run := ginEncodeRun(term, keys)
	if len(run) <= ginRunMaxBytes || len(keys) == 1 {
		return append(out, run)
	}
	mid := (len(keys) + 1) / 2
	out = ginSplitRuns(term, keys[:mid], out)
	return ginSplitRuns(term, keys[mid:], out)
}

func ginTermBound(term []byte) keyBound {
	return keyBound{lo: term, loInc: true, hi: prefixSuccessor(term), hiInc: false}
}

// ginRunAtOrAfter is the first run key of term at or after term ‖ key — the run holding key if any
// holds it.
func ginRunAtOrAfter(store *tableStore, term, key []byte) ([]byte, error) {
	b := ginTermBound(term)
	b.lo = append(append([]byte{}, term...), key...)
	if store.rows.root == nil {
		return nil, nil
	}
	return store.rows.root.endpointKey(b, store.leafSrc(), false)
}

// ginRunBefore is the last run key of term before term ‖ key.
func ginRunBefore(store *tableStore, term, key []byte) ([]byte, error) {
	b := ginTermBound(term)
	b.hi = append(append([]byte{}, term...), key...)
	if store.rows.root == nil {
		return nil, nil
	}
	return store.rows.root.endpointKey(b, store.leafSrc(), true)
}

func ginReplaceRun(store *tableStore, old []byte, runs [][]byte) error {
	if len(runs) == 1 && len(old) <= ginRunMaxBytes && len(runs[0]) <= ginRunMaxBytes {
		// One bounded operation within the caller's checkpoint. The
		// leaf tests the fences and the original payload before growing.
		return store.editIndexKeys([]indexEdit{{old: old, next: runs[0], slot: -1}}, nil)
	}
	if _, err := store.Remove(old); err != nil {
		return err
	}
	for _, r := range runs {
		if err := store.insertAbsent(r, nil, store.leafSrc()); err != nil {
			return err
		}
	}
	return nil
}

func ginSearchKeys(keys [][]byte, key []byte) (int, bool) {
	i := sort.Search(len(keys), func(i int) bool { return bytes.Compare(keys[i], key) >= 0 })
	return i, i < len(keys) && bytes.Equal(keys[i], key)
}

// ginInsert adds the posting (term, key) (gin.md §4.5). The run at or after term ‖ key takes the key
// (it holds a larger last key), split in halves when it outgrows ginRunMaxBytes. A key above every run
// joins the term's last run when that run stays within the limit, else starts a new run. false when
// the posting is already present.
func ginInsert(store *tableStore, term, key []byte) (bool, error) {
	run, err := ginRunAtOrAfter(store, term, key)
	if err != nil {
		return false, err
	}
	if run != nil {
		return ginInsertInRun(store, term, key, run)
	}
	prev, err := ginRunBefore(store, term, key)
	if err != nil {
		return false, err
	}
	if prev != nil {
		keys, err := ginDecodeRun(len(term), prev)
		if err != nil {
			return false, err
		}
		grown := ginEncodeRun(term, append(keys, append([]byte{}, key...)))
		if len(grown) <= ginRunMaxBytes {
			return true, ginReplaceRun(store, prev, [][]byte{grown})
		}
	}
	return store.Insert(ginEncodeRun(term, [][]byte{key}), nil)
}

func ginInsertInRun(store *tableStore, term, key, run []byte) (bool, error) {
	var scratch ginRunScratch
	keys, err := scratch.decode(len(term), run)
	if err != nil {
		return false, err
	}
	at, found := ginSearchKeys(keys, key)
	if found {
		return false, nil
	}
	keys = slices.Insert(keys, at, key)
	return true, ginReplaceRun(store, run, ginSplitRuns(term, keys, nil))
}

// ginRemove removes the posting (term, key) (gin.md §4.5): its run loses the key, and an emptied run
// is removed. false when the posting is absent.
func ginRemove(store *tableStore, term, key []byte) (bool, error) {
	run, err := ginRunAtOrAfter(store, term, key)
	if err != nil || run == nil {
		return false, err
	}
	var scratch ginRunScratch
	keys, err := scratch.decode(len(term), run)
	if err != nil {
		return false, err
	}
	at, found := ginSearchKeys(keys, key)
	if !found {
		return false, nil
	}
	keys = append(keys[:at], keys[at+1:]...)
	return true, ginReplaceSurvivors(store, run, term, keys)
}

func ginReplaceSurvivors(store *tableStore, run, term []byte, keys [][]byte) error {
	var replacement [1][]byte
	runs := replacement[:0]
	if len(keys) > 0 {
		runs = ginSplitRuns(term, keys, runs)
	}
	return ginReplaceRun(store, run, runs)
}

// indexEntry is one logical index entry with the length of its storage-key suffix.
type indexEntry struct {
	key     []byte
	skeyLen int
}

// indexEntryInsert inserts one logical index entry (entry ends in a skeyLen-byte storage key). A GIN
// entry term ‖ storage_key joins its term's posting runs (gin.md §4.5). Established GiST trees edit
// a metered path. A fresh GiST bulk build still uses flat records. False when already present.
func indexEntryInsert(istore *tableStore, kind indexKind, entry []byte, skeyLen int, meter *costMeter) (bool, error) {
	if istore.gist != nil {
		return istore.editGist(entry, true, meter)
	}
	if kind == indexGin {
		split := len(entry) - skeyLen
		return ginInsert(istore, entry[:split], entry[split:])
	}
	if kind == indexGist {
		// A bound or entry over its limit is refused here, before the flat store's own cap can be.
		nodeCap := istore.cap.gistNodeCap()
		if size, limit := len(entry)-skeyLen, gistMaxCover(nodeCap); size > limit {
			return false, gistRowSizeErr(size, limit)
		}
		if size := 4 + len(entry); size > nodeCap {
			return false, gistRowSizeErr(size, nodeCap)
		}
	}
	return istore.Insert(entry, nil)
}

// indexEntryRemove removes one logical index entry (see indexEntryInsert). false when it is absent.
func indexEntryRemove(istore *tableStore, kind indexKind, entry []byte, skeyLen int, meter *costMeter) (bool, error) {
	if istore.gist != nil {
		return istore.editGist(entry, false, meter)
	}
	if kind == indexGin {
		split := len(entry) - skeyLen
		return ginRemove(istore, entry[:split], entry[split:])
	}
	return istore.Remove(entry)
}

// indexBuildInsert fills an empty index store from its complete entry list, sorted by entry key
// (indexes.md §1): each entry its own record, or for GIN each term's storage keys packed greedily into
// posting runs (gin.md §4.5). Every insert is a right-edge append, so the built tree's shape is a
// function of the entry set — part of the byte contract.
func indexBuildInsert(istore *tableStore, kind indexKind, entries []indexEntry) error {
	dup := func() error { return newError(DataCorrupted, "index entry keys are unique (storage-key suffix)") }
	if kind != indexGin {
		for _, e := range entries {
			ok, err := indexEntryInsert(istore, kind, e.key, e.skeyLen, nil)
			if err != nil {
				return err
			}
			if !ok {
				return dup()
			}
		}
		return nil
	}
	for i := 0; i < len(entries); {
		term := entries[i].key[:len(entries[i].key)-entries[i].skeyLen]
		var keys [][]byte
		j := i
		for ; j < len(entries); j++ {
			e := entries[j]
			split := len(e.key) - e.skeyLen
			if !bytes.Equal(e.key[:split], term) {
				break
			}
			keys = append(keys, e.key[split:])
		}
		for _, run := range ginPackRuns(term, keys) {
			ok, err := istore.Insert(run, nil)
			if err != nil {
				return err
			}
			if !ok {
				return dup()
			}
		}
		i = j
	}
	return nil
}

// sortIndexEntries sorts entries by key (then storage-key length), the build order.
func sortIndexEntries(entries []indexEntry) {
	sort.Slice(entries, func(i, j int) bool {
		if c := bytes.Compare(entries[i].key, entries[j].key); c != 0 {
			return c < 0
		}
		return entries[i].skeyLen < entries[j].skeyLen
	})
}
