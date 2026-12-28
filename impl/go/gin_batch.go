package jed

import (
	"bytes"
	"encoding/binary"
	"slices"
)

// Compatibility pins for phase-two GIN edits (gin.md §5.1). The
// prepared entries already own the keys. Only UPDATE needs a window
// of temporary references to gather edits across row boundaries.
const (
	ginBatchMin   = 64
	ginEditWindow = 1024
)

func (e indexEntry) term() []byte    { return e.key[:len(e.key)-e.skeyLen] }
func (e indexEntry) posting() []byte { return e.key[len(e.key)-e.skeyLen:] }

// ginEditEntries returns false only for an insertion collision or an
// error. Absent removals are harmless under a writable CTE's read pin.
func ginEditEntries(store *tableStore, entries []indexEntry, insert bool, meter *costMeter) (bool, error) {
	var pending ginLeafEdits
	for len(entries) > 0 {
		if err := meter.Checkpoint(); err != nil {
			return false, err
		}
		n := min(len(entries), ginEditWindow)
		window := entries[:n]
		entries = entries[n:]
		if n < ginBatchMin {
			for _, e := range window {
				if insert {
					if ok, err := ginInsert(store, e.term(), e.posting()); !ok || err != nil {
						return ok, err
					}
				} else if _, err := ginRemove(store, e.term(), e.posting()); err != nil {
					return false, err
				}
			}
			continue
		}
		slices.SortFunc(window, func(a, b indexEntry) int { return bytes.Compare(a.key, b.key) })
		if !insert && cap(pending.edits) == 0 {
			pending.edits = make([]indexEdit, 0, n)
		}
		for len(window) > 0 {
			term := window[0].term()
			end := 1
			for end < len(window) && bytes.Equal(window[end].term(), term) {
				end++
			}
			if insert {
				if ok, err := ginAddPostings(store, term, window[:end], meter); !ok || err != nil {
					return ok, err
				}
			} else if err := pending.subtract(store, term, window[:end], meter); err != nil {
				return false, err
			}
			window = window[end:]
		}
		if !insert {
			if err := pending.flush(store, meter); err != nil {
				return false, err
			}
		}
	}
	return true, nil
}

// A sorted window can prepare edits across terms. Once a run has
// been visited no later request can touch its surviving postings.
type ginLeafEdits struct {
	edits   []indexEdit
	leaf    *pnode
	at      int // lower bound for the next request on leaf
	scratch ginRunScratch
}

func (p *ginLeafEdits) flush(store *tableStore, meter *costMeter) error {
	p.leaf = nil
	if err := store.editIndexKeys(p.edits, meter); err != nil {
		return err
	}
	p.edits = p.edits[:0]
	return nil
}

// Probe requests in ascending order. Reuse the current leaf until
// the next key passes it. A stale separator can route to the gap
// before the next leaf. Use the bounded successor search there.
func (p *ginLeafEdits) seek(store *tableStore, term, key []byte) ([]byte, error) {
	n := p.leaf
	// Dense edits usually need the very next slot. On a larger jump
	// reuse the leaf's prefix-aware search before descending again.
	if n != nil && p.at < n.keyLen() && n.compareKeyAt(p.at, key) < 0 {
		p.at, _ = n.search(key)
	}
	if n == nil || p.at == n.keyLen() {
		n = store.rows.root
		src := store.leafSrc()
		for !n.isLeaf() {
			child, err := resolveChild(n.children[n.childSlot(key)], src)
			if err != nil {
				return nil, err
			}
			n = child
		}
		p.leaf = n
		p.at, _ = n.search(key)
	}
	if p.at == n.keyLen() {
		b := ginTermBound(term)
		b.lo = key
		p.leaf = nil // successor may be on another page, no slot hint
		return store.rows.root.endpointKey(b, store.leafSrc(), false)
	}
	run := n.keyAt(p.at)
	if !bytes.HasPrefix(run, term) {
		return nil, nil // this slot may be the first run of the next term
	}
	p.at++
	return run, nil
}

// Merge the descending gap stream with the removals in reverse order.
// Joining adjacent gaps never needs more bytes than their original
// encodings. A zero count asks the caller to use the general decoder.
func ginSubtractGaps(term, run []byte, entries []indexEntry) ([]byte, int, error) {
	end, gaps, ok := ginRunHeader(run)
	if !ok || !gaps || end != len(term)+8 {
		return nil, 0, nil
	}
	maximum := binary.BigEndian.Uint64(run[len(term):])
	n := 0
	for n < len(entries) {
		k := entries[n].posting()
		if len(k) != 8 {
			return nil, 0, nil
		}
		if binary.BigEndian.Uint64(k) > maximum {
			break
		}
		n++
	}
	var buf [ginRunMaxBytes]byte
	out := buf[:end]
	body := run[end : len(run)-2]
	word, prev := maximum, uint64(0)
	i := n - 1
	kept, changed := false, false
	for {
		for i >= 0 && binary.BigEndian.Uint64(entries[i].posting()) > word {
			i--
		}
		if i >= 0 && binary.BigEndian.Uint64(entries[i].posting()) == word {
			changed = true
			i--
		} else {
			if kept {
				out = binary.AppendUvarint(out, prev-word)
			} else {
				binary.BigEndian.PutUint64(out[len(term):], word)
				kept = true
			}
			prev = word
		}
		if len(body) == 0 {
			break
		}
		delta, used := ginReadGap(body)
		if used <= 0 || body[used-1] == 0 || delta > word {
			return nil, 0, ginRunCorrupt()
		}
		word -= delta
		body = body[used:]
	}
	if !changed {
		return run, n, nil
	}
	if !kept {
		return nil, n, nil
	}
	copy(out, term)
	trailer := uint16(len(out) - end)
	if trailer != 0 {
		trailer |= ginGapFlag
	}
	return bytes.Clone(binary.BigEndian.AppendUint16(out, trailer)), n, nil
}

func (p *ginLeafEdits) subtract(store *tableStore, term []byte, entries []indexEntry, meter *costMeter) error {
	for len(entries) > 0 && store.rows.root != nil {
		if err := meter.Checkpoint(); err != nil {
			return err
		}
		run, err := p.seek(store, term, entries[0].key)
		if err != nil || run == nil {
			return err
		}
		var replacement [1][]byte
		runs := replacement[:0]
		edited, next, err := ginSubtractGaps(term, run, entries)
		if err != nil {
			return err
		}
		if next > 0 {
			entries = entries[next:]
			if bytes.Equal(run, edited) {
				continue
			}
			if len(edited) > 0 {
				runs = append(runs, edited)
			}
		} else {
			keys, err := p.scratch.decode(len(term), run)
			if err != nil {
				return err
			}
			kept := keys[:0]
			next = 0
			for _, k := range keys {
				for next < len(entries) && bytes.Compare(entries[next].posting(), k) < 0 {
					next++
				}
				if next < len(entries) && bytes.Equal(entries[next].posting(), k) {
					next++
				} else {
					kept = append(kept, k)
				}
			}
			if next == 0 {
				return ginRunCorrupt()
			}
			entries = entries[next:]
			if len(kept) == len(keys) {
				continue
			}
			if len(kept) > 0 {
				runs = ginSplitRuns(term, kept, runs)
			}
		}
		if len(run) <= ginRunMaxBytes && len(runs) <= 1 {
			var nextKey []byte
			if len(runs) != 0 {
				nextKey = runs[0]
			}
			if len(nextKey) <= len(run) {
				slot := -1
				if p.leaf != nil {
					slot = p.at - 1
				}
				p.edits = append(p.edits, indexEdit{old: run, next: nextKey, slot: slot})
				continue
			}
		}
		if err := p.flush(store, meter); err != nil {
			return err
		}
		if err := ginReplaceRun(store, run, runs); err != nil {
			return err
		}
	}
	return nil
}

func ginAddPostings(store *tableStore, term []byte, entries []indexEntry, meter *costMeter) (bool, error) {
	b := ginTermBound(term)
	for len(entries) > 0 && store.rows.root != nil {
		if err := meter.Checkpoint(); err != nil {
			return false, err
		}
		b.lo = entries[0].key
		run, err := store.rows.root.endpointKey(b, store.leafSrc(), false)
		if err != nil {
			return false, err
		}
		if run == nil {
			break
		}
		// Interior splits depend on the insertion order.
		if ok, err := ginInsertInRun(store, term, entries[0].posting(), run); !ok || err != nil {
			return ok, err
		}
		entries = entries[1:]
	}
	if len(entries) == 0 {
		return true, nil
	}

	// Every remaining posting extends this term. Write each completed
	// run only once, retaining the old tail if no new key fits.
	old, err := ginRunBefore(store, term, entries[0].posting())
	if err != nil {
		return false, err
	}
	var slots [ginRunMaxKeys][]byte
	keys := slots[:0]
	if old != nil {
		var d ginRunDecoder
		keys, err = d.appendRun(keys, len(term), old)
		if err != nil {
			return false, err
		}
	}
	for len(entries) > 0 {
		if err := meter.Checkpoint(); err != nil {
			return false, err
		}
		start := len(keys)
		var size ginRunSizer
		// Only the initial, pre-existing tail can have a nonempty prefix.
		for i := 1; i < len(keys); i++ {
			size.addDelta(keys[i-1], keys[i])
		}
		for _, e := range entries {
			k := e.posting()
			if len(keys) > 0 && bytes.Equal(keys[len(keys)-1], k) {
				return false, nil
			}
			if !size.tryAppend(len(term), keys, k) {
				break
			}
			keys = append(keys, k)
		}
		if len(keys) > start {
			run := ginEncodeRun(term, keys)
			if old != nil {
				err = ginReplaceRun(store, old, [][]byte{run})
			} else {
				err = store.insertAbsent(run, nil, store.leafSrc())
			}
			if err != nil {
				return false, err
			}
			entries = entries[len(keys)-start:]
		}
		old = nil
		keys = keys[:0]
	}
	return true, nil
}

func ginBatchUpdate(moves []indexMove) bool {
	removed, added := 0, 0
	for _, mv := range moves {
		removed += len(mv.removals)
		added += len(mv.insertions)
		if removed >= ginBatchMin || added >= ginBatchMin {
			return true
		}
	}
	return false
}

func ginEditMoves(store *tableStore, moves []indexMove, meter *costMeter) (bool, error) {
	window := make([]indexEntry, 0, ginEditWindow)
	for _, insert := range []bool{false, true} {
		for _, mv := range moves {
			keys, n := mv.removals, mv.oldLen
			if insert {
				keys, n = mv.insertions, mv.newLen
			}
			for _, key := range keys {
				window = append(window, indexEntry{key, n})
				if len(window) == ginEditWindow {
					if ok, err := ginEditEntries(store, window, insert, meter); !ok || err != nil {
						return ok, err
					}
					window = window[:0]
				}
			}
		}
		if ok, err := ginEditEntries(store, window, insert, meter); !ok || err != nil {
			return ok, err
		}
		window = window[:0]
	}
	return true, nil
}
