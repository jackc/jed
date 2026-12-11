package jed

// External merge sort with spill-to-disk for ORDER BY (spec/design/spill.md). A sorter accumulates
// pushed rows up to a work-memory budget; when a file-backed database exceeds it, the sorter
// stable-sorts the in-memory run and spills it to a temporary file, then k-way-merges all runs at
// finish, reproducing the in-memory stable sort byte-for-byte (spill.md §4/§6).
//
// Not a §8 byte contract (spill.md §6): spill changes WHEN rows are resident, never WHAT a query
// observes (results + cost are invariant — the sort is unmetered, cost.md §3). So the run file's
// bytes are a per-core internal self-describing row codec, round-tripped only within one core during
// one query while the database file is unchanged — not the §8 on-disk record format. Stdlib I/O only
// (no dependency — CLAUDE.md §14; pure Go, no cgo — §13).

import (
	"bufio"
	"container/heap"
	"encoding/binary"
	"io"
	"slices"
)

// DefaultWorkMem is the default work-memory budget, in bytes (256 MiB) — the OpenOptions.WorkMem
// default (spec/design/spill.md §2, api.md §2.1). Matches the buffer-pool default so a RAM-sized
// ORDER BY stays fully in memory under the default; a host bounds a hostile/large sort by lowering
// it. A handle setting, never stored in the file.
const defaultWorkMem = 256 * 1024 * 1024

// rowBytes is a row's resident bytes for the work_mem spill decision: the shared logical size
// schedule of spec/design/memory.md §3 — the same number the query-memory account charges for sort
// and spill state (§6.6), so every core spills at the same input row. Rows reach a sorter or spill
// structure with their untouched slots NULLed (§6.1), so no lazy reference hides a backing block.
func rowBytes(row storedRow) int {
	return int(memRowBytes(row))
}

// cmpRows is the stable comparator over the ORDER BY keys: the first non-equal key decides; a full
// tie is 0 (the stable sort keeps input order — spill.md §6).
func cmpRows(keys []orderSlot, a, b storedRow) int {
	for _, k := range keys {
		if c := keyCmp(a[k.idx], b[k.idx], k.descending, k.nullsFirst); c != 0 {
			return c
		}
	}
	return 0
}

// sorter is the external merge sorter (spec/design/spill.md §4). Push rows, then finish to read them
// back in ORDER BY order. Bounds resident memory to budget bytes by spilling sorted runs; an
// in-memory database (no spill host) or unlimited budget keeps everything resident and just
// stable-sorts at the end.
type sorter struct {
	keys      []orderSlot
	budget    int       // 0 ⇒ unlimited (never spill)
	spill     spillHost // nil ⇒ never spill (in-memory database)
	buf       []storedRow
	bufBytes  int
	runLevels []uint8     // binary compaction levels; at most 64 live runs
	runs      []spillFile // spilled run files, in input order (run 0 = first chunk — spill.md §6)
	total     int
	// charge is the query-memory charge of the resident run (memory.md §6.4): reserved per pushed
	// row, returned when a run spills, and handed to the sortedRows at finish so it is returned when
	// the sorted output's emission completes.
	charge *stateCharge
}

func newSorter(keys []orderSlot, budget int, spill spillHost, charge *stateCharge) *sorter {
	return &sorter{keys: keys, budget: budget, spill: spill, charge: charge}
}

func (s *sorter) close() {
	for _, run := range s.runs {
		_ = run.close()
	}
	s.runs = nil
	s.buf = nil
	s.charge.releaseAll()
}

func (s *sorter) canSpill() bool { return s.spill != nil && s.budget > 0 }

// push adds one row, spilling the current run when the in-memory buffer exceeds the budget or when
// the account rejects the row's reservation — the rejected row is never charged and leaves with the
// run (memory.md §6.6). A sorter that cannot spill returns the 54P05 for the caller to pass through
// costMeter.costFirst (memory.md §6.7).
func (s *sorter) push(row storedRow) error {
	rejected := false
	if s.canSpill() {
		bytes := rowBytes(row)
		rejected = !s.charge.tryReserveDirect(int64(bytes))
		s.bufBytes += bytes
	} else if s.charge.active() {
		if err := s.charge.reserveDirect(int64(rowBytes(row))); err != nil {
			return err
		}
	}
	s.total++
	s.buf = append(s.buf, row)
	if s.canSpill() && (rejected || s.bufBytes > s.budget) {
		return s.spillRun()
	}
	return nil
}

func (s *sorter) sortBuf() {
	slices.SortStableFunc(s.buf, func(a, b storedRow) int { return cmpRows(s.keys, a, b) })
}

// spillRun stable-sorts the in-memory buffer and writes it as one sorted run file, then clears it.
func (s *sorter) spillRun() error {
	s.sortBuf()
	f, err := s.spill.create("sort")
	if err != nil {
		return err
	}
	w := bufio.NewWriter(&spillAppender{f: f})
	spillWriteU64(w, uint64(len(s.buf)))
	for _, row := range s.buf {
		spillWriteRow(w, row)
	}
	if err := w.Flush(); err != nil {
		_ = f.close()
		return ioError(err)
	}
	s.runs = append(s.runs, f)
	s.runLevels = append(s.runLevels, 0)
	s.buf = nil
	s.bufBytes = 0
	// The run left memory: its rows' charge goes with it (memory.md §6.4/§6.6).
	s.charge.releaseAll()
	for len(s.runs) > 1 {
		n := len(s.runs)
		if s.runLevels[n-1] != s.runLevels[n-2] {
			break
		}
		merged, err := s.mergeRunPair(s.runs[n-2], s.runs[n-1])
		if err != nil {
			return err
		}
		level := s.runLevels[n-1] + 1
		s.runs = append(s.runs[:n-2], merged)
		s.runLevels = append(s.runLevels[:n-2], level)
	}
	return nil
}

// Binary compaction bounds both the final merge fan-in and the run directory.
// Merges join adjacent input intervals, retaining the old stable tie-break.
// The merged run replaces both inputs, which it closes (deleting them) on success or failure.
// Each head read back from a run reserves its row_bytes while it is held (memory.md §6.8) on a
// sibling of the sorter's charge; a head the account rejects is held uncharged.
func (s *sorter) mergeRunPair(left, right spillFile) (spillFile, error) {
	heads := s.charge.sibling()
	defer heads.releaseAll()
	a, err := openRunSource(left)
	if err != nil {
		_ = right.close()
		return nil, err
	}
	defer a.close()
	b, err := openRunSource(right)
	if err != nil {
		return nil, err
	}
	defer b.close()
	f, err := s.spill.create("merge")
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			_ = f.close()
		}
	}()
	w := bufio.NewWriter(&spillAppender{f: f})
	spillWriteU64(w, a.remaining+b.remaining)
	ar, ah, err := a.next()
	if err != nil {
		return nil, err
	}
	var aCharged, bCharged int64
	if ah {
		aCharged = chargeMergeHead(heads, true, ar)
	}
	br, bh, err := b.next()
	if err != nil {
		return nil, err
	}
	if bh {
		bCharged = chargeMergeHead(heads, true, br)
	}
	for ah || bh {
		if ah && (!bh || cmpRows(s.keys, ar, br) <= 0) {
			spillWriteRow(w, ar)
			popped := aCharged
			aCharged = 0
			ar, ah, err = a.next()
			if err == nil && ah {
				aCharged = chargeMergeHead(heads, true, ar)
			}
			heads.release(popped)
		} else {
			spillWriteRow(w, br)
			popped := bCharged
			bCharged = 0
			br, bh, err = b.next()
			if err == nil && bh {
				bCharged = chargeMergeHead(heads, true, br)
			}
			heads.release(popped)
		}
		if err != nil {
			return nil, err
		}
	}
	if err = w.Flush(); err != nil {
		return nil, ioError(err)
	}
	keep = true
	return f, nil
}

// finish returns the rows in ORDER BY order. With no spilled run this is the unchanged in-memory
// stable sort (the dominant RAM-sized fast path); otherwise it stable-sorts the final partial buffer
// and k-way-merges it with the runs.
func (s *sorter) finish() (*sortedRows, error) {
	s.sortBuf()
	heads := s.charge.sibling()
	charge := s.charge
	s.charge = nil
	if len(s.runs) == 0 {
		rows := s.buf
		s.buf = nil
		return &sortedRows{mem: rows, charge: charge}, nil
	}
	// Sources: each spilled run, then the final in-memory buffer last (the latest input positions →
	// the highest source index, the tie-break that reproduces input order — spill.md §6).
	sources := make([]*mergeSource, 0, len(s.runs)+1)
	for i, run := range s.runs {
		src, err := openRunSource(run)
		if err != nil {
			for _, o := range sources {
				o.close()
			}
			for _, rest := range s.runs[i+1:] {
				_ = rest.close()
			}
			s.runs = nil
			charge.releaseAll()
			return nil, err
		}
		sources = append(sources, src)
	}
	sources = append(sources, &mergeSource{mem: s.buf})
	h := &mergeHeap{keys: s.keys}
	m := &merger{sources: sources, heap: h, heads: heads}
	for i, src := range sources {
		row, ok, err := src.next()
		if err != nil {
			for _, o := range sources {
				o.close()
			}
			heads.releaseAll()
			charge.releaseAll()
			return nil, err
		}
		if ok {
			h.items = append(h.items, &mergeItem{row: row, source: i, charged: m.chargeHead(i, row)})
		}
	}
	heap.Init(h)
	s.runs = nil
	s.buf = nil
	return &sortedRows{merge: m, charge: charge}, nil
}

// sortedRows is the sorted output stream (spec/design/spill.md §4). The window/projection loop pulls
// rows one at a time, so neither the input nor the output is re-materialized in the spill case.
type sortedRows struct {
	stream interface {
		next() (storedRow, bool, error)
		close()
	}
	mem    []storedRow // set for the no-spill case
	memPos int
	merge  *merger // set for the spill case
	// charge is the sort (or spool) state's remaining query-memory charge (memory.md §6.4/§6.6),
	// returned by release when the emission completes, or by close.
	charge *stateCharge
}

// release returns the sorted output's remaining query-memory charge — the emission completed
// (memory.md §6.4). close does the same; this names the spec'd release point.
func (r *sortedRows) release() {
	if r != nil {
		r.charge.releaseAll()
	}
}

// next returns the next row in sort order, or ok=false at the end.
func (r *sortedRows) next() (storedRow, bool, error) {
	if r.stream != nil {
		return r.stream.next()
	}
	if r.merge != nil {
		return r.merge.next()
	}
	if r.memPos >= len(r.mem) {
		return nil, false, nil
	}
	row := r.mem[r.memPos]
	r.memPos++
	return row, true, nil
}

// close releases any spill run files still open (a LIMIT can stop the merge before every run is
// drained — spill.md §4). A no-op for the in-memory case.
func (r *sortedRows) close() {
	r.charge.releaseAll()
	if r.stream != nil {
		r.stream.close()
	}
	if r.merge != nil {
		r.merge.heads.releaseAll()
		for _, s := range r.merge.sources {
			s.close()
		}
	}
}

// merger is the k-way merge over the run/buffer sources (spec/design/spill.md §4).
type merger struct {
	sources []*mergeSource
	heap    *mergeHeap
	// heads is the charge of the heads read back from spilled runs (memory.md §6.8): each reserves
	// its row_bytes as it enters the heap and is released when it leaves. The final in-memory
	// buffer's rows are already charged with it, so its heads reserve nothing. The merge cannot spill
	// further, so a head whose reservation the account rejects is held uncharged (at most one row
	// per run).
	heads *stateCharge
}

// chargeHead reserves a head from source i if it fits, returning the bytes it holds: a spilled
// run's row is new memory; a rejected head, and the in-memory buffer's, hold nothing.
func (m *merger) chargeHead(i int, row storedRow) int64 {
	return chargeMergeHead(m.heads, m.sources[i].isFile, row)
}

// chargeMergeHead is the shared head-reservation rule (memory.md §6.8): a head read back from a
// run file try-reserves its row_bytes; anything else, or a rejected head, holds nothing.
func chargeMergeHead(heads *stateCharge, fromFile bool, row storedRow) int64 {
	if !heads.active() || !fromFile {
		return 0
	}
	bytes := memRowBytes(row)
	if heads.tryReserveDirect(bytes) {
		return bytes
	}
	return 0
}

// next returns the next row in order. The popped head's source replaces it (reserved first), then
// the popped head's charge is released as the row leaves the merge.
func (m *merger) next() (storedRow, bool, error) {
	if m.heap.Len() == 0 {
		return nil, false, nil
	}
	it := heap.Pop(m.heap).(*mergeItem)
	row, ok, err := m.sources[it.source].next()
	if err != nil {
		return nil, false, err
	}
	if ok {
		heap.Push(m.heap, &mergeItem{row: row, source: it.source, charged: m.chargeHead(it.source, row)})
	}
	m.heads.release(it.charged)
	return it.row, true, nil
}

// mergeSource is one merge input: a spilled run file (read back lazily, one row at a time) or the
// final in-memory buffer.
type mergeSource struct {
	isFile    bool
	f         spillFile
	r         *bufio.Reader
	remaining uint64
	mem       []storedRow
	memIdx    int
}

// openRunSource reads a spilled run back from its start; it owns f, closing (deleting) it when the
// run is exhausted, on close, or here on failure.
func openRunSource(f spillFile) (*mergeSource, error) {
	r := bufio.NewReader(spillReader(f))
	remaining, err := spillReadU64(r)
	if err != nil {
		_ = f.close()
		return nil, ioError(err)
	}
	return &mergeSource{isFile: true, f: f, r: r, remaining: remaining}, nil
}

func (s *mergeSource) next() (storedRow, bool, error) {
	if !s.isFile {
		if s.memIdx >= len(s.mem) {
			return nil, false, nil
		}
		row := s.mem[s.memIdx]
		s.memIdx++
		return row, true, nil
	}
	if s.remaining == 0 {
		s.close() // exhausted — close + delete the run file eagerly
		return nil, false, nil
	}
	s.remaining--
	row, err := spillReadRow(s.r)
	if err != nil {
		return nil, false, ioError(err)
	}
	return row, true, nil
}

func (s *mergeSource) close() {
	if s.isFile && s.f != nil {
		_ = s.f.close()
		s.f = nil
	}
}

// mergeItem is a heap entry: the current head row of a source. The heap is a MIN-heap by the order
// keys, ties broken by the lowest source index — exactly input order, reproducing the in-memory
// stable sort (spec/design/spill.md §6).
type mergeItem struct {
	row    storedRow
	source int
	// charged is the query-memory bytes this head holds (zero for the in-memory buffer's rows).
	charged int64
}

type mergeHeap struct {
	items []*mergeItem
	keys  []orderSlot
}

func (h *mergeHeap) Len() int { return len(h.items) }
func (h *mergeHeap) Less(i, j int) bool {
	a, b := h.items[i], h.items[j]
	if c := cmpRows(h.keys, a.row, b.row); c != 0 {
		return c < 0
	}
	return a.source < b.source
}
func (h *mergeHeap) Swap(i, j int) { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *mergeHeap) Push(x any)    { h.items = append(h.items, x.(*mergeItem)) }
func (h *mergeHeap) Pop() any {
	old := h.items
	n := len(old)
	it := old[n-1]
	h.items = old[:n-1]
	return it
}

// ---- per-core self-describing run codec (spill.md §4) ------------------------------------------

func spillWriteU32(w *bufio.Writer, n uint32) {
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], n)
	_, _ = w.Write(b[:])
}

func spillWriteU64(w *bufio.Writer, n uint64) {
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], n)
	_, _ = w.Write(b[:])
}

func spillWriteBytes(w *bufio.Writer, b []byte) {
	spillWriteU32(w, uint32(len(b)))
	_, _ = w.Write(b)
}

func spillWriteRow(w *bufio.Writer, row storedRow) {
	spillWriteU32(w, uint32(len(row)))
	for _, v := range row {
		spillWriteValue(w, v)
	}
}

func spillWriteValue(w *bufio.Writer, v Value) {
	switch v.kind {
	case ValNull:
		_ = w.WriteByte(0)
	case ValInt:
		_ = w.WriteByte(1)
		spillWriteU64(w, uint64(v.num))
	case ValBool:
		_ = w.WriteByte(2)
		if v.boolVal() {
			_ = w.WriteByte(1)
		} else {
			_ = w.WriteByte(0)
		}
	case ValText:
		_ = w.WriteByte(3)
		spillWriteBytes(w, []byte(v.str()))
	case ValBpchar:
		_ = w.WriteByte(24)
		spillWriteBytes(w, []byte(v.str()))
	case ValDecimal:
		_ = w.WriteByte(4)
		neg, scale, groups := v.decimal().toCodec()
		if neg {
			_ = w.WriteByte(1)
		} else {
			_ = w.WriteByte(0)
		}
		spillWriteU32(w, scale)
		spillWriteU32(w, uint32(len(groups)))
		for _, g := range groups {
			var gb [2]byte
			binary.LittleEndian.PutUint16(gb[:], g)
			_, _ = w.Write(gb[:])
		}
	case ValHost:
		if v.isBytea() {
			// bytea (the preloaded type) — tag 5: its body.
			_ = w.WriteByte(5)
			spillWriteBytes(w, []byte(v.str()))
			break
		}
		if c, ok := v.hostCarried(); ok {
			// A float, decimal, interval or jsonb class's host value — tag 28: its type's interned
			// id, then its class's built-in value.
			_ = w.WriteByte(28)
			spillWriteU32(w, uint32(v.hostType().internID()))
			spillWriteValue(w, c)
			break
		}
		if v.hostInline() {
			// An integer- or bool-class host value — tag 27: its type's interned id, then the
			// integer (a boolean's 0 or 1); the type's class tells the form back.
			_ = w.WriteByte(27)
			spillWriteU32(w, uint32(v.hostType().internID()))
			spillWriteU64(w, uint64(v.num))
			break
		}
		// A host value — tag 26: its type's interned id (process-local, as a spill file is) then
		// its body (host-types.md §3).
		_ = w.WriteByte(26)
		spillWriteU32(w, uint32(v.num))
		spillWriteBytes(w, []byte(v.str()))
	case ValFloat32:
		_ = w.WriteByte(13)
		spillWriteU64(w, uint64(v.num))
	case ValFloat64:
		_ = w.WriteByte(14)
		spillWriteU64(w, uint64(v.num))
	case ValDate:
		_ = w.WriteByte(17)
		spillWriteU64(w, uint64(v.num))
	case ValTime:
		// Time — tag 25 (the i64 µs since midnight); internal scratch format (spec/design/time.md).
		_ = w.WriteByte(25)
		spillWriteU64(w, uint64(v.num))
	case ValTimestamp:
		_ = w.WriteByte(7)
		spillWriteU64(w, uint64(v.num))
	case ValTimestamptz:
		_ = w.WriteByte(8)
		spillWriteU64(w, uint64(v.num))
	case ValInterval:
		// Interval — tag 12 (tags 9/10/11 are the unfetchedValue forms below); months, days, micros.
		_ = w.WriteByte(12)
		spillWriteU32(w, uint32(v.interval().Months))
		spillWriteU32(w, uint32(v.interval().Days))
		spillWriteU64(w, uint64(v.interval().Micros))
	case ValComposite:
		// Composite — tag 15: field count then each field value, recursive (spec/design/composite.md).
		// Internal merge-sort scratch format only, so the recursion needs no type context.
		_ = w.WriteByte(15)
		spillWriteU32(w, uint32(len(*v.composite())))
		for _, f := range *v.composite() {
			spillWriteValue(w, f)
		}
	case ValArray:
		// Array — tag 16: ndim, then per-dimension (length, lower bound), then each element value,
		// recursive (spec/design/array.md). Internal merge-sort scratch format; the full shape
		// round-trips (multidim + custom bounds).
		_ = w.WriteByte(16)
		a := v.arrayVal()
		spillWriteU32(w, uint32(a.Ndim()))
		for d := 0; d < a.Ndim(); d++ {
			spillWriteU32(w, uint32(a.Dims[d]))
			spillWriteU32(w, uint32(a.Lbounds[d]))
		}
		for _, el := range a.Elements {
			spillWriteValue(w, el)
		}
	case ValRange:
		// Range — tag 18: the flags byte (EMPTY/LB_INF/UB_INF/LB_INC/UB_INC) then each present bound
		// value, recursive (spec/design/ranges.md §4). Internal merge-sort scratch format only, so the
		// recursion needs no element-type context — the bound Values round-trip themselves. A range
		// column can ride a spilling sort as a carried (non-key) column even before range ORDER BY
		// lands (R3), so it must spill faithfully now.
		rv := v.rangeVal()
		var flags byte
		if rv.Empty {
			flags |= 0x01
		}
		if rv.Lower == nil {
			flags |= 0x02
		}
		if rv.Upper == nil {
			flags |= 0x04
		}
		if rv.LowerInc {
			flags |= 0x08
		}
		if rv.UpperInc {
			flags |= 0x10
		}
		_ = w.WriteByte(18)
		_ = w.WriteByte(flags)
		if !rv.Empty {
			if rv.Lower != nil {
				spillWriteValue(w, *rv.Lower)
			}
			if rv.Upper != nil {
				spillWriteValue(w, *rv.Upper)
			}
		}
	case ValJSON:
		// json — tag 19: the verbatim text (spec/design/json.md). Internal merge-sort scratch format
		// only; a json/jsonb column can ride a spilling sort as a carried column, so it must spill
		// faithfully.
		_ = w.WriteByte(19)
		spillWriteBytes(w, []byte(v.str()))
	case ValJSONB:
		// jsonb — tag 20: the canonical text (jsonbOut → jsonbIn round-trips exactly, since the
		// output is canonical), spec/design/json.md.
		_ = w.WriteByte(20)
		spillWriteBytes(w, []byte(jsonbOut(v.jsonb())))
	case ValJSONPath:
		// jsonpath — tag 22: its canonical text (jsonpath.md §1), as a json value spills.
		_ = w.WriteByte(22)
		spillWriteBytes(w, []byte(v.str()))
	case ValEnum:
		// An enum — tag 23: the label then its sort key. Read back as a fresh entry, which compares
		// and renders as the shared one does (spec/design/enum.md §3).
		_ = w.WriteByte(23)
		e := v.enumLabel()
		spillWriteBytes(w, []byte(e.Label))
		spillWriteBytes(w, e.SortKey)
	case valUnfetched:
		// An untouched large-value reference rides along to the output unread (spill.md §4); spill
		// it opaquely so it round-trips, never resolving it. The same pass-through covers an
		// inline-deferred value (lazy-record.md §5b) — tag 21.
		switch v.unfetched().Form {
		case 0x00:
			_ = w.WriteByte(21)
			if u := v.unfetched(); u.bare {
				// The run file holds the 0x00 form's body: the length, then the payload.
				body := u.body()
				spillWriteBytes(w, append(appendU16(nil, uint16(len(body))), body...))
			} else {
				spillWriteBytes(w, u.body())
			}
		case tagExternal:
			_ = w.WriteByte(9)
			spillWriteU32(w, v.unfetched().FirstPage)
			_, _ = w.Write(v.unfetched().firstTag[:])
			spillWriteU32(w, v.unfetched().StoredLen)
		case tagInlineComp:
			_ = w.WriteByte(10)
			spillWriteU32(w, v.unfetched().RawLen)
			spillWriteBytes(w, v.unfetched().Comp)
		case tagExternalComp:
			_ = w.WriteByte(11)
			spillWriteU32(w, v.unfetched().FirstPage)
			_, _ = w.Write(v.unfetched().firstTag[:])
			spillWriteU32(w, v.unfetched().StoredLen)
			spillWriteU32(w, v.unfetched().RawLen)
		}
	}
}

func spillReadU8(r *bufio.Reader) (byte, error) { return r.ReadByte() }

// spillReadTag reads a spilled external value's 16-byte first-page tag.
func spillReadTag(r *bufio.Reader) (pageTag, error) {
	var tag pageTag
	_, err := io.ReadFull(r, tag[:])
	return tag, err
}

func spillReadU32(r *bufio.Reader) (uint32, error) {
	var b [4]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint32(b[:]), nil
}

func spillReadU64(r *bufio.Reader) (uint64, error) {
	var b [8]byte
	if _, err := io.ReadFull(r, b[:]); err != nil {
		return 0, err
	}
	return binary.LittleEndian.Uint64(b[:]), nil
}

func spillReadBytes(r *bufio.Reader) ([]byte, error) {
	n, err := spillReadU32(r)
	if err != nil {
		return nil, err
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	return b, nil
}

func spillReadRow(r *bufio.Reader) (storedRow, error) {
	ncols, err := spillReadU32(r)
	if err != nil {
		return nil, err
	}
	row := make(storedRow, ncols)
	for i := range row {
		v, err := spillReadValue(r)
		if err != nil {
			return nil, err
		}
		row[i] = v
	}
	return row, nil
}

func spillReadValue(r *bufio.Reader) (Value, error) {
	tag, err := spillReadU8(r)
	if err != nil {
		return Value{}, err
	}
	switch tag {
	case 0:
		return NullValue(), nil
	case 1:
		n, err := spillReadU64(r)
		return IntValue(int64(n)), err
	case 2:
		b, err := spillReadU8(r)
		return BoolValue(b != 0), err
	case 3:
		b, err := spillReadBytes(r)
		return TextValue(string(b)), err
	case 24:
		b, err := spillReadBytes(r)
		return bpcharValue(string(b)), err
	case 4:
		neg, err := spillReadU8(r)
		if err != nil {
			return Value{}, err
		}
		scale, err := spillReadU32(r)
		if err != nil {
			return Value{}, err
		}
		ng, err := spillReadU32(r)
		if err != nil {
			return Value{}, err
		}
		groups := make([]uint16, ng)
		var gb [2]byte
		for i := range groups {
			if _, err := io.ReadFull(r, gb[:]); err != nil {
				return Value{}, err
			}
			groups[i] = binary.LittleEndian.Uint16(gb[:])
		}
		return DecimalValue(decimalFromCodec(neg != 0, scale, groups)), nil
	case 5:
		b, err := spillReadBytes(r)
		return ByteaValue(b), err
	case 13, 14, 17:
		n, err := spillReadU64(r)
		kind := ValFloat32
		if tag == 14 {
			kind = ValFloat64
		}
		if tag == 17 {
			kind = ValDate
		}
		return Value{kind: kind, num: int64(n)}, err
	case 25:
		n, err := spillReadU64(r)
		return TimeValue(int64(n)), err
	case 7:
		n, err := spillReadU64(r)
		return TimestampValue(int64(n)), err
	case 8:
		n, err := spillReadU64(r)
		return TimestamptzValue(int64(n)), err
	// Tags 9/10/11/21 reload a deferred value's pointer fields. The run file cannot carry runtime
	// handles, so the reloaded unfetchedValue keeps the NIL SENTINEL handles (types == nil, the Go zero
	// value) — it rides the sort output UNREAD by contract (spill.md §4), and touching one stays
	// the loud pre-B4 poison panic (resolveUnfetchedSelf; bplus-reshape.md §5).
	case 9:
		first, err := spillReadU32(r)
		if err != nil {
			return Value{}, err
		}
		tag, err := spillReadTag(r)
		if err != nil {
			return Value{}, err
		}
		length, err := spillReadU32(r)
		return Value{kind: valUnfetched, ref: &unfetchedValue{Form: tagExternal, FirstPage: first, firstTag: tag, StoredLen: length}}, err
	case 10:
		raw, err := spillReadU32(r)
		if err != nil {
			return Value{}, err
		}
		comp, err := spillReadBytes(r)
		return Value{kind: valUnfetched, ref: &unfetchedValue{Form: tagInlineComp, RawLen: raw, Comp: comp}}, err
	case 11:
		first, err := spillReadU32(r)
		if err != nil {
			return Value{}, err
		}
		tag, err := spillReadTag(r)
		if err != nil {
			return Value{}, err
		}
		stored, err := spillReadU32(r)
		if err != nil {
			return Value{}, err
		}
		raw, err := spillReadU32(r)
		return Value{kind: valUnfetched, ref: &unfetchedValue{Form: tagExternalComp, FirstPage: first, firstTag: tag, StoredLen: stored, RawLen: raw}}, err
	case 22:
		body, err := spillReadBytes(r)
		return JSONPathValue(string(body)), err
	case 26:
		id, err := spillReadU32(r)
		if err != nil {
			return Value{}, err
		}
		b, err := spillReadBytes(r)
		return hostValueOf(hostTypeByID(int64(id)), string(b)), err
	case 27:
		id, err := spillReadU32(r)
		if err != nil {
			return Value{}, err
		}
		n, err := spillReadU64(r)
		return hostIntValueOf(hostTypeByID(int64(id)), int64(n)), err
	case 28:
		id, err := spillReadU32(r)
		if err != nil {
			return Value{}, err
		}
		c, err := spillReadValue(r)
		return hostClassValueOf(hostTypeByID(int64(id)), c), err
	case 23:
		label, err := spillReadBytes(r)
		if err != nil {
			return Value{}, err
		}
		key, err := spillReadBytes(r)
		if err != nil {
			return Value{}, err
		}
		return enumValue(&enumLabel{Label: string(label), SortKey: key}), nil
	case 21:
		body, err := spillReadBytes(r)
		return Value{kind: valUnfetched, ref: &unfetchedValue{Form: 0x00, Comp: body}}, err
	case 12:
		months, err := spillReadU32(r)
		if err != nil {
			return Value{}, err
		}
		days, err := spillReadU32(r)
		if err != nil {
			return Value{}, err
		}
		micros, err := spillReadU64(r)
		return IntervalValue(Interval{Months: int32(months), Days: int32(days), Micros: int64(micros)}), err
	case 15:
		n, err := spillReadU32(r)
		if err != nil {
			return Value{}, err
		}
		fields := make([]Value, n)
		for i := range fields {
			f, err := spillReadValue(r)
			if err != nil {
				return Value{}, err
			}
			fields[i] = f
		}
		return CompositeValue(fields), nil
	case 16:
		ndim, err := spillReadU32(r)
		if err != nil {
			return Value{}, err
		}
		dims := make([]int, ndim)
		lbounds := make([]int32, ndim)
		n := 1
		if ndim == 0 {
			n = 0
		}
		for d := 0; d < int(ndim); d++ {
			ln, err := spillReadU32(r)
			if err != nil {
				return Value{}, err
			}
			lb, err := spillReadU32(r)
			if err != nil {
				return Value{}, err
			}
			dims[d] = int(ln)
			lbounds[d] = int32(lb)
			n *= int(ln)
		}
		elems := make([]Value, n)
		for i := range elems {
			el, err := spillReadValue(r)
			if err != nil {
				return Value{}, err
			}
			elems[i] = el
		}
		return arrayValueOf(&ArrayVal{Dims: dims, Lbounds: lbounds, Elements: elems}), nil
	case 18:
		flags, err := spillReadU8(r)
		if err != nil {
			return Value{}, err
		}
		if flags&0x01 != 0 {
			return RangeValue(emptyRangeVal()), nil
		}
		lbInf := flags&0x02 != 0
		ubInf := flags&0x04 != 0
		var lower, upper *Value
		if !lbInf {
			lo, err := spillReadValue(r)
			if err != nil {
				return Value{}, err
			}
			lower = &lo
		}
		if !ubInf {
			hi, err := spillReadValue(r)
			if err != nil {
				return Value{}, err
			}
			upper = &hi
		}
		return RangeValue(&RangeVal{
			Empty:    false,
			Lower:    lower,
			Upper:    upper,
			LowerInc: flags&0x08 != 0,
			UpperInc: flags&0x10 != 0,
		}), nil
	case 19:
		b, err := spillReadBytes(r)
		if err != nil {
			return Value{}, err
		}
		return JSONValue(string(b)), nil
	case 20:
		b, err := spillReadBytes(r)
		if err != nil {
			return Value{}, err
		}
		node, err := jsonbIn(string(b))
		if err != nil {
			return Value{}, io.ErrUnexpectedEOF
		}
		return JSONBValue(node), nil
	default:
		return Value{}, io.ErrUnexpectedEOF
	}
}
