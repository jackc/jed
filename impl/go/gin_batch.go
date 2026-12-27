package jed

import (
	"bytes"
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
	edits []indexEdit
	leaf  *pnode
	at    int // lower bound for the next request on leaf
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

func (p *ginLeafEdits) subtract(store *tableStore, term []byte, entries []indexEntry, meter *costMeter) error {
	var buf [4 * ginRunMaxBytes]byte
	var slots [ginRunMaxBytes/3 + 1][]byte
	for len(entries) > 0 && store.rows.root != nil {
		if err := meter.Checkpoint(); err != nil {
			return err
		}
		run, err := p.seek(store, term, entries[0].key)
		if err != nil || run == nil {
			return err
		}
		d := ginRunDecoder{buf: buf[:0]}
		keys, err := d.appendRun(slots[:0], len(term), run)
		if err != nil {
			return err
		}
		kept := keys[:0]
		next := 0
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
		var replacement [1][]byte
		runs := replacement[:0]
		if len(kept) > 0 {
			runs = ginSplitRuns(term, kept, runs)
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
	var slots [ginRunMaxBytes/3 + 1][]byte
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
		for _, e := range entries {
			k := e.posting()
			if len(keys) > 0 && bytes.Equal(keys[len(keys)-1], k) {
				return false, nil
			}
			grown := append(keys, k)
			if len(keys) > 0 && !ginRunFits(len(term), grown) {
				break
			}
			keys = grown
		}
		if len(keys) > start {
			if old != nil {
				if _, err := store.Remove(old); err != nil {
					return false, err
				}
			}
			if err := store.insertAbsent(ginEncodeRun(term, keys), nil, store.leafSrc()); err != nil {
				return false, err
			}
			entries = entries[len(keys)-start:]
		}
		old = nil
		keys = keys[:0]
	}
	return true, nil
}

// Any key that fits in a multi-key run is at most 64 bytes, so the
// shared and suffix lengths both occupy one byte. Avoid allocating
// candidate encodings for each prefix of a run.
func ginRunFits(termLen int, keys [][]byte) bool {
	prev := keys[len(keys)-1]
	size := termLen + len(prev) + 2
	for _, k := range keys[:len(keys)-1] {
		if size > ginRunMaxBytes || len(k) > ginRunMaxBytes {
			return false
		}
		size += 2 + len(k) - ginSharedPrefix(prev, k)
		prev = k
	}
	return size <= ginRunMaxBytes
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
