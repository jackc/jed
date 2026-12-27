package jed

// indexEdit changes a key-only record. A replacement stays ordered
// between its neighbours. Growth requires a standalone edit and a fit
// check. An empty replacement deletes the record. See gin.md §5.2.
type indexEdit struct {
	old, next []byte
	slot      int // a hint from subtraction until verified on the current leaf
}

// An earlier edit may have rebalanced this leaf or shifted its slots.
func (n *pnode) locateIndexEdit(e *indexEdit) (int, bool) {
	if e.slot >= 0 && e.slot < n.keyLen() && n.compareKeyAt(e.slot, e.old) == 0 {
		return e.slot, true
	}
	return n.search(e.old)
}

// The caller found the first old key. Locate the remaining slots before
// changing any of them. The original extrema bound both the routing
// interval and the compressed prefix. Re-seek after any rebalance.
func (n *pnode) planIndexEdits(slot int, run *deleteRun, cap pageCap, shape leafShape) bool {
	last := n.keyLen() - 1
	for i := range run.edits {
		e := &run.edits[i]
		if i > 0 {
			if slot == last {
				break
			}
			var found bool
			slot, found = n.locateIndexEdit(e)
			if !found {
				break
			}
		}
		if len(e.next) == 0 {
			run.count++
		} else if slot == 0 && n.compareKeyAt(0, e.next) > 0 || slot == last && n.compareKeyAt(last, e.next) < 0 {
			// Disjoint posting ranges keep interior edits between both fences.
			break
		} else if growth := len(e.next) - len(e.old); growth > 0 {
			// Only a standalone replacement may grow. Use the original
			// payload even if the new keys would share a longer prefix.
			if len(run.edits) != 1 || !n.payloadAtMost(cap.c-growth, cap, shape) {
				break
			}
		}
		e.slot = slot
		run.used++
	}
	return run.used != 0
}

// Edit the owned leaf in place. Replacements need no shifting. If records
// disappear, move each stretch of unaffected slots at most once, keeping
// lazy references for records still backed by the packed page.
func (n *pnode) applyIndexEdits(edits []indexEdit, removed int) {
	n.closeGap()
	n.trackWeight()
	n.sizes = nil
	if removed == 0 && n.compactSlots {
		// Slot numbers survive but keys change. At commit the original
		// key section must be rebuilt from the current run keys.
		n.sameRows = false
		for _, e := range edits {
			n.wsum += len(e.next) - int(n.weights[e.slot])
			n.weights[e.slot] = uint32(len(e.next))
			n.putPrivate(e.slot, e.next, nil)
		}
		return
	}
	if n.lazyBase != nil {
		n.rowSetChanged()
		if n.keys == nil && removed < len(edits) {
			n.keys = make([][]byte, len(n.lazy))
			n.vals = make([]storedRow, len(n.lazy))
		}
	}
	shift := func(from, end, gap int) {
		if gap == 0 || from == end {
			return
		}
		copy(n.weights[from-gap:], n.weights[from:end])
		if n.lazyBase != nil {
			copy(n.lazy[from-gap:], n.lazy[from:end])
		}
		if n.keys != nil {
			copy(n.keys[from-gap:], n.keys[from:end])
			copy(n.vals[from-gap:], n.vals[from:end])
		}
	}
	from, gap := 0, 0
	for _, e := range edits {
		shift(from, e.slot, gap)
		from = e.slot + 1
		n.wsum += len(e.next) - int(n.weights[e.slot])
		if len(e.next) == 0 {
			gap++
			continue
		}
		dst := e.slot - gap
		n.keys[dst] = e.next
		n.vals[dst] = nil
		n.weights[dst] = uint32(len(e.next))
		if n.lazyBase != nil {
			n.lazy[dst] = -1
		}
	}
	if gap == 0 {
		return
	}
	end := len(n.weights)
	shift(from, end, gap)
	n.weights = n.weights[:end-gap]
	if n.lazyBase != nil {
		n.lazy = n.lazy[:end-gap]
	}
	if n.keys != nil {
		clear(n.keys[end-gap:])
		clear(n.vals[end-gap:])
		n.keys = n.keys[:end-gap]
		n.vals = n.vals[:end-gap]
	}
}

// All keys here belong to a zero-column index. Their record weight and
// pending bytes are exactly their key length. The tree and staged map
// have separate lifetimes, especially across savepoints.
func (s *tableStore) editIndexKeys(edits []indexEdit, meter *costMeter) error {
	// A later old key cannot be an earlier replacement in this sorted
	// batch. An initially empty map has no prior versions to release.
	unstage := !s.stagedKeys.isEmpty()
	src, shape := s.leafSrc(), s.writeShape()
	for len(edits) > 0 {
		if meter != nil {
			if err := meter.Checkpoint(); err != nil {
				return err
			}
		}
		run := deleteRun{edits: edits}
		_, ok, err := s.rows.remove(edits[0].old, false, &run, s.cap, shape, src)
		if err != nil {
			return err
		}
		if !ok {
			// Growth or a change outside the leaf's extrema needs both paths.
			e := edits[0]
			found, err := s.Remove(e.old)
			if err != nil {
				return err
			}
			if !found {
				return newError(DataCorrupted, "index record disappeared during maintenance")
			}
			if err := s.insertAbsent(e.next, nil, src); err != nil {
				return err
			}
			edits = edits[1:]
			continue
		}
		for _, e := range edits[:run.used] {
			if unstage {
				s.unstage(e.old)
			}
			if len(e.next) > 0 {
				s.stage(e.next, int64(len(e.next)))
			}
		}
		edits = edits[run.used:]
	}
	return nil
}
