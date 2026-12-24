package jed

// Bounded top-k selection for a blocking ORDER BY ... LIMIT (planner.md §4, spill.md §5).
// The heap root is the worst retained row. A monotonically increasing input position completes
// the ORDER BY comparator, so ties retain exactly the stable full-sort order.

import (
	"container/heap"
	"slices"
)

type topKItem struct {
	row  storedRow
	keys [][]byte // one per collated key; nil for the all-C streaming lane
	pos  uint64
}

type topKHeap struct {
	items    []topKItem
	order    []orderSlot
	collated bool
}

func (h topKHeap) Len() int { return len(h.items) }
func (h topKHeap) Less(i, j int) bool {
	// container/heap is a min-heap; invert the exact order so the worst row is the root.
	return compareTopKItems(h.items[i], h.items[j], h.order, h.collated) > 0
}
func (h topKHeap) Swap(i, j int) { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *topKHeap) Push(x any)   { h.items = append(h.items, x.(topKItem)) }
func (h *topKHeap) Pop() any {
	n := len(h.items)
	x := h.items[n-1]
	h.items = h.items[:n-1]
	return x
}

func compareTopKItems(a, b topKItem, order []orderSlot, collated bool) int {
	c := 0
	if collated {
		c = cmpDecorated(a.keys, a.row, b.keys, b.row, order)
	} else {
		c = cmpRowsByOrder(a.row, b.row, order)
	}
	if c != 0 {
		return c
	}
	if a.pos < b.pos {
		return -1
	}
	if a.pos > b.pos {
		return 1
	}
	return 0
}

type topKKeeper struct {
	k         int64
	nextPos   uint64
	collated  bool
	selection topKHeap
	// charge is the retained rows' query-memory charge when the heap is sort state (the
	// streaming-sort lane, memory.md §6.4); nil (inert) for the eager top-k selection, whose rows
	// are Q1 buffer rows. A rejected reservation returns 54P05 from push for the caller's costFirst.
	charge *stateCharge
	// decorations is the retained items' collation decorations (memory.md §6.8), when the heap is
	// collated: each retained item reserves its sort keys with its row, released when it is evicted
	// or the heap is finished. nil (inert) unless withDecorations.
	decorations *stateCharge
	// meter charges every pushed row's sort keys (cost.md §3 "sort_key / hash_key"), including the
	// rows the heap discards.
	meter *costMeter
}

func newTopKKeeper(k int64, order []orderSlot, collated bool, m *costMeter) *topKKeeper {
	return &topKKeeper{k: k, collated: collated, selection: topKHeap{order: order, collated: collated}, meter: m}
}

// withDecorations charges the retained items' collation decorations to acct (memory.md §6.8). A
// rejected reservation returns 54P05 from push for the caller's costFirst.
func (t *topKKeeper) withDecorations(acct queryAccount) *topKKeeper {
	if t.collated {
		t.decorations = newStateCharge(acct)
	}
	return t
}

func (t *topKKeeper) push(row storedRow) error {
	item := topKItem{row: row, pos: t.nextPos}
	t.nextPos++
	if t.collated {
		var err error
		item.keys, err = collationKeysForRow(row, t.selection.order, t.meter)
		if err != nil {
			return err
		}
	} else if err := chargeSortKeys(t.meter, row, t.selection.order); err != nil {
		return err
	}
	// A collated LIMIT 0 must still build every sort key: the old decorate-sort path could trap
	// here after scan/filter completed. The all-C path has no fallible sort work to preserve.
	if t.k == 0 {
		return nil
	}
	if int64(t.selection.Len()) < t.k {
		if t.charge.active() {
			if err := t.charge.reserveDirect(memRowBytes(item.row)); err != nil {
				return err
			}
		}
		if t.decorations.active() {
			if err := t.decorations.reserveDirect(memSortKeyBytes(item.keys)); err != nil {
				return err
			}
		}
		heap.Push(&t.selection, item)
		return nil
	}
	if compareTopKItems(item, t.selection.items[0], t.selection.order, t.collated) < 0 {
		if t.charge.active() {
			// The newcomer is reserved before the evicted row is released (memory.md §6.4).
			if err := t.charge.reserveDirect(memRowBytes(item.row)); err != nil {
				return err
			}
			t.charge.release(memRowBytes(t.selection.items[0].row))
		}
		if t.decorations.active() {
			if err := t.decorations.reserveDirect(memSortKeyBytes(item.keys)); err != nil {
				return err
			}
			t.decorations.release(memSortKeyBytes(t.selection.items[0].keys))
		}
		t.selection.items[0] = item
		heap.Fix(&t.selection, 0)
	}
	return nil
}

// competitive checks an oversized all-C row before handing the heap to
// the sorter. A later tie loses. A loser still goes through offer for cost.
func (t *topKKeeper) competitive(row storedRow) bool {
	return int64(t.selection.Len()) < t.k || (t.k > 0 && cmpRowsByOrder(row, t.selection.items[0].row, t.selection.order) < 0)
}

// offer is push for a caller that reuses its row: it reports whether the heap kept row, and a row it
// did not keep stays the caller's to overwrite. Charges and the retained set are exactly push's.
func (t *topKKeeper) offer(row storedRow) (kept bool, err error) {
	if t.k == 0 {
		return false, t.push(row)
	}
	if t.collated || int64(t.selection.Len()) < t.k {
		return true, t.push(row)
	}
	if err := chargeSortKeys(t.meter, row, t.selection.order); err != nil {
		return false, err
	}
	item := topKItem{row: row, pos: t.nextPos}
	t.nextPos++
	// A full heap keeps the newcomer only when it sorts strictly before the root; an equal key loses
	// to the root's earlier input position.
	if compareTopKItems(item, t.selection.items[0], t.selection.order, false) >= 0 {
		return false, nil
	}
	if t.charge.active() {
		// The newcomer is reserved before the evicted row is released (memory.md §6.4).
		if err := t.charge.reserveDirect(memRowBytes(item.row)); err != nil {
			return false, err
		}
		t.charge.release(memRowBytes(t.selection.items[0].row))
	}
	t.selection.items[0] = item
	heap.Fix(&t.selection, 0)
	return true, nil
}

func (t *topKKeeper) finish() []storedRow {
	items := t.selection.items
	// compareTopKItems is a total order (pos breaks every tie), so an unstable sort is exact.
	slices.SortFunc(items, func(a, b topKItem) int {
		return compareTopKItems(a, b, t.selection.order, t.collated)
	})
	// Undecorated: the decorations go (memory.md §6.8).
	t.decorations.releaseAll()
	rows := make([]storedRow, len(items))
	for i := range items {
		rows[i] = items[i].row
	}
	return rows
}

// topKRows consumes the already-materialized pre-sort sequence. Expression ORDER BY values have
// already been appended by the caller; collated sort keys are built for every input row, in input
// order, before any output is returned, preserving the full sort's error timing.
func topKRows(rows []storedRow, order []orderSlot, k int64, acct queryAccount, m *costMeter) ([]storedRow, error) {
	collated := false
	for _, key := range order {
		if key.collation != nil {
			collated = true
			break
		}
	}
	t := newTopKKeeper(k, order, collated, m).withDecorations(acct)
	for i, row := range rows {
		if err := t.push(row); err != nil {
			t.decorations.releaseAll()
			return nil, err
		}
		rows[i] = nil // release discarded rows as the consumed input backing slice is walked
	}
	return t.finish(), nil
}
