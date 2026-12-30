package jed

// Host-function batch prefetch (spec/design/extensibility.md §4.2.1) — speculative batch, scalar
// replay. An evaluation site that already holds a chunk of rows asks hostBatch.setRow to call each
// eligible host function ONCE over the chunk's argument columns, then replays its ordinary
// row-at-a-time evaluation with the batch installed on the evalEnv. The reHostFunc eval arm still
// charges, guards, and type-checks per row exactly as before, and evaluates its arguments and
// short-circuits NULL for any row the batch cannot answer; for a prefetched row it takes the kernel's
// outcome from the cache, skipping the argument evaluation that would charge nothing, raise nothing,
// and not short-circuit. So rows, cost, abort points, and errors are identical to batch-of-one by
// construction.
//
// A site that holds its rows (the emitProject buffer) prefetches from them directly. A site that
// PULLS its rows (the streaming scan, the streaming sort / spool) first fills a readAhead window from
// its source — pulling is not a metered event there, and a source error is deferred to the row where
// the batch-of-one pull would have raised it (§4.2.1 "In-hand and pulled sites"). Mirrors
// impl/rust/src/executor/host_batch.rs.

// hostBatchRows is the largest chunk a site prefetches (extensibility.md §4.2.1).
const hostBatchRows = 1024

// readAheadRows is the largest read-ahead window a pulled site fills (extensibility.md §4.2.1): every
// pulled row is a fresh allocation the window keeps alive only to batch, so the window stays small —
// still 64× fewer kernel crossings.
const readAheadRows = 64

// hostBatchSlot is one eligible call node's prefetched outcomes over the site's current chunk.
type hostBatchSlot struct {
	// node identifies the call in this site's expression list. A call
	// in a subquery never matches.
	node *rExpr
	// base is the site row index of the chunk's first row.
	base int
	// valid is how many chunk rows the prefetch settled: the whole chunk, or through the row the
	// kernel reported failing. A row at or past base+valid starts a new chunk.
	valid int
	// member maps each chunk row to its batch row — the index of its result in results — or -1 when the
	// row has no prefetched outcome (a NULL / unevaluable argument) or its outcome was already taken on
	// replay. Its length is the chunk's row count.
	member []int32
	// A successful strict packed gather omits only rejections and
	// NULLs. A boxed gather can also omit a deferred or failed input.
	strictPacked bool
	// A typed result leaves the prefix in lanes.out. Other
	// consumers use results. An error belongs to batch row answered.
	typed    *hostFuncEntry
	argCost  int64 // fixed work of checked arguments on a typed reader hit
	operand  int   // aggregate index for an operand's calls
	filtered bool  // only prefetch this operand with a prepared selection
	answered int
	results  []Value
	err      error
	// cols is the argument-column buffer handed to the kernel, reused from chunk to chunk. A kernel may
	// return an argument column as its results (an identity map); that is harmless, since a chunk's
	// results are dead once the next prefetch refills cols.
	cols [][]Value
	// out is the result storage handed to the kernel, reused from chunk to chunk (its capacity is the
	// largest chunk so far, so a well-shaped kernel never grows it).
	out []Value
	// lanes is a lane kernel's argument and output lanes, reused from chunk to chunk as cols is.
	lanes hostLaneScratch
	// A complete packed gather can seed the next call with the same
	// inputs before invoking the kernel. Only setInput's forward pass
	// uses these links. Staged inputs are consumed in that same pass.
	nextInput *hostBatchSlot
	shared    []*hostPackedColumn // by argument, only for overlapping strict gathers
	staged    bool
	stagedN   int
	needSizes bool
	// repeated points back to the first identical immutable floating
	// call. origin identifies a complete result in this setInput only.
	repeated *hostBatchSlot
	origin   *hostBatchSlot
	// sizes is each batch row's size-scaled argument charge (hostFuncEntry.sizeCharge), measured
	// when the function declares one, so replay charges it without re-evaluating the arguments.
	sizes []int64
	// ctx is the speculative call context the prefetch binds (host_context.go).
	ctx HostContext
	// disabled is set once a prefetch's kernel used its context in a way that must happen at
	// replay's point (a charge, a reservation, a failure): the chunk is discarded and every later
	// row of the site calls the kernel batch-of-one.
	disabled bool
}

// hostBatch holds the prefetched host-function outcomes of one evaluation site (extensibility.md
// §4.2.1). Owned by one site (one goroutine); never shared.
type hostBatch struct {
	// row is the site's current row index, set by setRow before each row's evaluation.
	row   int
	slots []hostBatchSlot
	// scratch is the meter a prefetch evaluates arguments under; trivially evaluable arguments never
	// charge it.
	scratch costMeter
	shared  []*hostPackedColumn
	// Optional WHERE selection shared by all slots of a direct fold.
	filter      *typedScan
	outputs     []hostFoldOutput
	windowOnly  bool                 // a missed window needs ordered evaluation
	selections  []aggregateSelection // FILTER masks indexed by operand
	branchBound int64                // variable predicate and expression costs per row
}

// triviallyEvaluable reports whether e is free and cannot raise, so a prefetch may evaluate it
// without a meter: a column or outer-column reference, a parameter, or a scalar constant.
func triviallyEvaluable(e *rExpr) bool {
	switch e.kind {
	case reColumn, reOuterColumn, reParam,
		reConstInt, reConstBool, reConstText, reConstDecimal, reConstFloat32, reConstFloat64,
		reConstJson, reConstJsonb, reConstJsonPath,
		reConstTimestamp, reConstTimestamptz, reConstDate, reConstInterval, reConstNull, reConstEnum, reConstHost,
		reConstBpchar:
		return true
	default:
		return false
	}
}

// unfetchedArg reports whether a column argument's stored value is still unfetched (a deferred large
// value, large-values.md §14): resolving it is engine I/O that can raise, so the prefetch leaves that
// row to replay (extensibility.md §4.2.1 rule 2).
func unfetchedArg(a *rExpr, row storedRow, env *evalEnv) bool {
	switch a.kind {
	case reColumn:
		return row[a.index].kind == valUnfetched
	case reOuterColumn:
		return env.outer[len(env.outer)-a.level][a.index].kind == valUnfetched
	default:
		return false
	}
}

// collectHostCalls appends the eligible call nodes reachable from e (extensibility.md §4.2.1): a
// batch-kernel, non-Volatile host call with at least one argument, all trivially evaluable, reached
// only through nodes that evaluate every operand (a cast, unary minus, NOT, IS [NOT] NULL, arithmetic,
// comparison). A staged consumer binds and checks computed arguments
// in separate selected slots before it submits any calls.
// A zero-argument call is never prefetched: its kernel receives no columns, so it could
// not learn the batch's row count.
func collectHostCalls(e *rExpr, ext *hostRegistry, slots []hostBatchSlot, staged bool) []hostBatchSlot {
	switch e.kind {
	case reHostFunc:
		if len(e.sargs) == 0 || !e.hostEntry(ext).batchable() {
			return slots
		}
		if e.hostInfo != nil && e.hostInfo.prep != nil && e.hostInfo.prep.err != nil {
			// A call whose prepare failed fails at its first call, which replay reaches.
			return slots
		}
		for _, a := range e.sargs {
			if !staged && !triviallyEvaluable(a) {
				return slots
			}
		}
		return append(slots, hostBatchSlot{node: e})
	case reCast, reNeg, reNot, reIsNull:
		return collectHostCalls(e.operand, ext, slots, staged)
	case reArith, reCompare:
		slots = collectHostCalls(e.lhs, ext, slots, staged)
		return collectHostCalls(e.rhs, ext, slots, staged)
	default:
		return slots
	}
}

// newHostBatch returns the batch for a site that evaluates every expression of exprs once per row,
// or nil when no call in them is eligible (§4.2.1).
func newHostBatch(exprs []*rExpr, ext *hostRegistry) *hostBatch {
	return newFoldBatch(exprs, nil, ext, nil, nil)
}

// A direct fold evaluates its keys and operands at the same row. Collect
// both sets without constructing an extra expression list for the scan.
func newFoldBatch(exprs []*rExpr, specs []aggSpec, ext *hostRegistry, types []colType, env *evalEnv) *hostBatch {
	return bindFoldBatch(exprs, specs, ext, types, env, false)
}

func bindFoldBatch(exprs []*rExpr, specs []aggSpec, ext *hostRegistry, types []colType, env *evalEnv, staged bool) *hostBatch {
	var slots []hostBatchSlot
	for _, e := range exprs {
		slots = collectHostCalls(e, ext, slots, false)
	}
	first := len(slots)
	for i := range specs {
		if op := specs[i].operand; op != nil {
			start := len(slots)
			slots = collectHostCalls(op, ext, slots, staged)
			for j := start; j < len(slots); j++ {
				slots[j].operand = i
				slots[j].filtered = specs[i].filter != nil
			}
		}
	}
	filtered := types != nil && hasAggregateFilter(specs)
	if len(slots) == 0 && !filtered {
		return nil
	}
	b := &hostBatch{slots: slots, scratch: costMeter{scalarLimit: defaultScalarBytes}}
	if filtered {
		b.outputs = make([]hostFoldOutput, len(specs))
		b.windowOnly = true
	}
	// Bind each operand to its own contiguous calls once the slot array
	// is stable. A buffered site has no packed inputs to bind.
	for first < len(slots) {
		i, end := slots[first].operand, first+1
		for end < len(slots) && slots[end].operand == i {
			end++
		}
		if out, ok := bindHostFoldOutput(&specs[i], slots[first:end], ext, types, env); ok {
			if b.outputs == nil {
				b.outputs = make([]hostFoldOutput, len(specs))
			}
			b.outputs[i] = out
			if out.root != nil && out.root.node.result.IsFloat() {
				b.windowOnly = true
			}
		}
		first = end
	}
	if types != nil && len(slots) > 1 {
		b.shared = linkPackedInputs(slots, ext)
	}
	return b
}

// setRow makes row i of the site current. When a slot's chunk does not settle it, prefetch a new
// chunk starting at i over rows[i:end] (at most hostBatchRows rows, further capped by the meter's
// headroom).
func (b *hostBatch) setRow(i int, rows []storedRow, end int, env *evalEnv, meter *costMeter) {
	b.setInput(i, rows, nil, end, env, meter)
}

// One of rows and leaf supplies the arguments. A direct fold already
// holds the leaf and does not need to construct a row buffer.
func (b *hostBatch) setInput(i int, rows []storedRow, leaf *pnode, end int, env *evalEnv, meter *costMeter) {
	b.prefetchInput(i, rows, leaf, end, env, meter, false)
}

// The mask can span several prefix refills. Its positions are
// relative to first, even when the next call starts mid-window.
type hostInputMask struct {
	first int
	words *[4]uint64
}

func (m hostInputMask) selectedAt(i int) bool {
	j := i - m.first
	return m.words[j/64]&(uint64(1)<<(63-j%64)) != 0
}

// A whole window can borrow an earlier result until it either completes
// or gives the remaining rows to the ordinary visitor.
func (b *hostBatch) prefetchInput(i int, rows []storedRow, leaf *pnode, end int, env *evalEnv, meter *costMeter, borrow bool) {
	b.row = i
	// Leaf and start are common within this pass. The end can still
	// differ between calls with different declared costs.
	for _, c := range b.shared {
		c.rows = 0
	}
	var filter hostInputMask
	if b.filter != nil && b.filter.bound {
		filter = hostInputMask{b.filter.first, &b.filter.batch.selected}
		end = min(end, b.filter.first+b.filter.left)
	}
	for k := range b.slots {
		slot := &b.slots[k]
		slot.origin = nil
		if slot.needsInput(i) {
			active := filter
			if slot.filtered {
				// A record visitor uses already prefetched answers or
				// evaluates this call on demand after its own FILTER.
				if !borrow {
					continue
				}
				active = hostInputMask{i, &b.selections[slot.operand].selected}
			}
			headroom, metered := meter.headroom()
			slot.prefetch(i, rows, leaf, end, env, &b.scratch, meter, headroom, metered, active)
			if !borrow && slot.origin != nil && slot.origin != slot {
				slot.copyPackedResult(slot.origin)
			}
		}
	}
}

// The visitor consumes positions independently and may refill a source
// before a sibling. Detach before handing it any part of this window.
func (b *hostBatch) detachResults() {
	for i := range b.slots {
		s := &b.slots[i]
		if s.origin != nil && s.origin != s {
			s.copyPackedResult(s.origin)
		}
	}
}

func (s *hostBatchSlot) windowResult() *hostBatchSlot {
	if s.origin != nil {
		return s.origin
	}
	return s
}

func (slot *hostBatchSlot) needsInput(i int) bool {
	return !slot.disabled && (i < slot.base || i >= slot.base+slot.valid)
}

// reset forgets every chunk — the site's row indexes restart (a new read-ahead window). nil-safe.
func (b *hostBatch) reset() {
	if b == nil {
		return
	}
	for k := range b.slots {
		b.slots[k].valid = 0
		b.slots[k].member = b.slots[k].member[:0]
	}
}

// A hit proves that the row's arguments were available and, for strict
// calls, non-NULL. The direct fold can skip their second decode.
func (b *hostBatch) ready(node *rExpr) *hostBatchSlot {
	if b == nil {
		return nil
	}
	for k := range b.slots {
		slot := &b.slots[k]
		if slot.node != node {
			continue
		}
		i := b.row - slot.base
		if !slot.disabled && i >= 0 && i < slot.valid && slot.member[i] >= 0 {
			return slot
		}
		return nil
	}
	return nil
}

// take returns the prefetched value or prefix error with its argument
// charge. A miss calls the kernel for just this row.
func (b *hostBatch) take(node *rExpr) (v Value, ok bool, size int64, err error) {
	slot := b.ready(node)
	if slot == nil {
		return Value{}, false, 0, nil
	}
	i := b.row - slot.base
	m := int(slot.member[i])
	slot.member[i] = -1
	if m < len(slot.sizes) {
		size = slot.sizes[m]
	} else {
		size = slot.argCost
	}
	if m < slot.answered {
		if slot.typed != nil {
			// A group handed over to spill may need an owned scalar.
			return slot.typed.laneResultValue(&slot.lanes.out, m), true, size, nil
		}
		return slot.results[m], true, size, nil
	}
	return Value{}, true, size, slot.err
}

// Only read fixed slots and bare, already resident strings. Leave lazy
// bodies, out-of-line values and any decode error to ordered evaluation.
func prefetchLeafArg(n *pnode, i, c int) (Value, bool) {
	p, at := n.stored(i)
	if p == nil {
		v := n.vals[at][c]
		return v, v.kind != valUnfetched
	}
	r := &p.dirs.regions[c]
	if r.width > 0 {
		v, err := p.fixedAt(r, c, at)
		return v, err == nil
	}
	if r.lazy == nil && stringPayload(p.colTypes[c]) {
		span, ok := p.valueSpan(c, at, nil)
		if !ok {
			return NullValue(), true
		}
		if len(span) > 0 && span[0] == tagInlineBare {
			v, err := valueFromPayload(p.colTypes[c], span[1:])
			return v, err == nil
		}
	}
	return Value{}, false
}

// prefetch fills this slot's chunk starting at site row start. The kernel runs under a speculative
// context whose cancellation check reads meter; a call that uses the context otherwise disables the
// slot (hostBatchSlot.disabled).
func (slot *hostBatchSlot) prefetch(start int, rows []storedRow, leaf *pnode, end int, env *evalEnv, scratch, meter *costMeter, headroom int64, metered bool, filter hostInputMask) {
	call := slot.node
	hf := call.hostEntry(env.exec.session.env.hosts)
	strict := call.hostStrict(hf)
	n := min(end-start, hostBatchRows)
	// Every replayed row charges at least the declared cost, so the kernel never runs on more rows
	// than the remaining budget could pay for, plus the one that trips it (§4.2.1).
	if metered && hf.cost > 0 {
		if payable := max(headroom, 0) / hf.cost; payable < int64(n) {
			n = int(payable) + 1
		}
	}
	slot.base = start
	if src := slot.repeated; src != nil && src.origin != nil && src.valid == n {
		slot.origin, slot.err = src, nil
		slot.valid, slot.answered, slot.strictPacked = src.valid, src.answered, src.strictPacked
		return
	}
	// A sibling can have a different declared cost. Accept its gather
	// only after independently bounding this invocation's row range.
	batchRows, direct := slot.stagedN, slot.staged && len(slot.member) == n
	slot.staged = false
	if !direct {
		if cap(slot.member) < n {
			slot.member = make([]int32, n)
		}
		slot.member = slot.member[:n]
		slot.sizes = slot.sizes[:0]
		if leaf != nil && leaf.packed != nil && hf.laneKernel != nil {
			batchRows, direct = slot.gatherPacked(leaf.packed, hf, strict, env, scratch, filter)
		}
	}
	slot.strictPacked = direct && strict
	if direct {
		if next := slot.nextInput; next != nil && next.needsInput(start) {
			next.stagePacked(slot, hf.laneArgs, batchRows)
		}
		// The gather records payload sizes. Each consumer applies its
		// own declared price after passing on the unscaled inputs.
		if hf.perByte == 0 {
			slot.sizes = slot.sizes[:0]
		} else {
			for i, size := range slot.sizes {
				slot.sizes[i] = saturatingCostMul(hf.perByte, size)
			}
		}
	} else {
		batchRows = slot.gatherValues(rows, leaf, hf, strict, env, scratch, filter)
	}
	slot.results, slot.err, slot.answered = nil, nil, 0
	slot.valid = n
	if batchRows > 0 {
		slot.ctx.bindFunc(hf, env.exec, env.rng, meter, call.hostColl, call.hostInfo, true)
		if slot.typed != nil {
			if !direct {
				hf.fillLanes(&slot.lanes, coerceSigBatch(call.hostArgs(), slot.cols))
			}
			slot.answered, slot.err = hf.runTypedLanes(&slot.ctx, batchRows, &slot.lanes)
		} else {
			if cap(slot.out) < batchRows {
				slot.out = make([]Value, 0, n)
			}
			if direct {
				slot.results, slot.err = hf.callLanes(&slot.ctx, batchRows, slot.out[:0], &slot.lanes)
			} else {
				slot.results, slot.err = hf.callBatch(&slot.ctx, slot.cols, batchRows, slot.out[:0], &slot.lanes, call.hostArgs())
			}
			slot.answered = len(slot.results)
		}
		if slot.ctx.abandoned {
			// The kernel charged, reserved or failed through its context: those must happen at
			// replay's point, so the chunk is dropped and the site calls the kernel row by row.
			slot.disabled = true
			slot.results, slot.err, slot.answered = nil, nil, 0
			return
		}
	}
	if slot.err != nil {
		// The chunk settles through the failing row; a later row starts a new chunk.
		for k, m := range slot.member {
			if int(m) == slot.answered {
				slot.valid = k + 1
				break
			}
		}
	} else if direct && slot.answered == batchRows {
		slot.origin = slot
	}
}

// gatherValues is the general route for boxed kernels, rows already in
// hand and any leaf input that could not go directly into typed lanes.
func (slot *hostBatchSlot) gatherValues(rows []storedRow, leaf *pnode, hf *hostFuncEntry, strict bool, env *evalEnv, scratch *costMeter, filter hostInputMask) int {
	call, start, n := slot.node, slot.base, len(slot.member)
	if slot.cols == nil {
		slot.cols = make([][]Value, len(call.sargs))
	}
	cols := slot.cols
	for j := range cols {
		if cap(cols[j]) < n {
			cols[j] = make([]Value, 0, n)
		}
		cols[j] = cols[j][:0]
	}
	// Gather the argument columns over the chunk rows whose arguments are all fetched, and non-NULL
	// for a strict call; member maps each such chunk row to its batch row.
	batchRows := 0
	slot.sizes = slot.sizes[:0]
rows:
	for k := range n {
		var row storedRow
		if leaf == nil {
			row = rows[start+k]
		}
		slot.member[k] = -1
		if filter.words != nil && !filter.selectedAt(start+k) {
			continue
		}
		for j, a := range call.sargs {
			var v Value
			var available bool
			if leaf != nil && a.kind == reColumn {
				v, available = prefetchLeafArg(leaf, start+k, a.index)
			} else if !unfetchedArg(a, row, env) {
				var err error
				v, err = a.eval(row, env, scratch)
				available = err == nil
			}
			if !available || (strict && v.kind == ValNull) {
				for jj := range j { // drop this row's arguments already gathered
					cols[jj] = cols[jj][:batchRows]
				}
				continue rows
			}
			cols[j] = append(cols[j], v)
		}
		if hf.perByte > 0 {
			var size int64
			for j := range cols {
				size = saturatingCostAdd(size, memPayloadBytes(cols[j][batchRows]))
			}
			slot.sizes = append(slot.sizes, saturatingCostMul(hf.perByte, size))
		}
		slot.member[k] = int32(batchRows)
		batchRows++
	}
	return batchRows
}

// readAhead is a pulled site's read-ahead window (extensibility.md §4.2.1 "In-hand and pulled sites"):
// rows read ahead of replay from a source whose pull is not a metered event, plus the site's batches
// over them. The site hands rows out one at a time with next and evaluates each through its unchanged
// per-row pipeline.
type readAhead struct {
	// rows is the current window, in source order.
	rows []storedRow
	// pos is the window index of the next row to hand out.
	pos int
	// deferred is a source error met while filling the window — raised once every row read before it
	// has been handed out (exactly where the batch-of-one pull would have raised it), dropped if
	// replay stops first.
	deferred error
	// ended is set once the source reported its end.
	ended bool
	// filter is the site's WHERE prefetch, if its predicate has an eligible call.
	filter *hostBatch
	// project is the site's projection prefetch, if a projection item has an eligible call.
	project *hostBatch
}

// newReadAhead returns the window for a site evaluating filter (nil if none) and project per row, or
// nil when neither has an eligible call — the site then pulls row by row as before.
func newReadAhead(filter *rExpr, project []*rExpr, ext *hostRegistry) *readAhead {
	var fb *hostBatch
	if filter != nil {
		fb = newHostBatch([]*rExpr{filter}, ext)
	}
	pb := newHostBatch(project, ext)
	if fb == nil && pb == nil {
		return nil
	}
	return &readAhead{filter: fb, project: pb}
}

// restart points the window at a new source (the next interval of an interval-set scan).
func (r *readAhead) restart() {
	r.rows = r.rows[:0]
	r.pos = 0
	r.deferred = nil
	r.ended = false
}

// next returns the window index of the next source row, refilling the window with up to `window` rows from
// pull once it is spent; ok=false at the source's end; or the deferred source error once every row
// read before it has been handed out.
func (r *readAhead) next(window int, pull func() (storedRow, bool, error)) (int, bool, error) {
	if r.pos == len(r.rows) {
		if err := r.deferred; err != nil {
			r.deferred = nil
			return 0, false, err
		}
		if r.ended {
			return 0, false, nil
		}
		r.rows = r.rows[:0]
		r.pos = 0
		r.filter.reset()
		r.project.reset()
		for len(r.rows) < max(window, 1) {
			row, ok, err := pull()
			if err != nil {
				r.deferred = err
				break
			}
			if !ok {
				r.ended = true
				break
			}
			r.rows = append(r.rows, row)
		}
		if len(r.rows) == 0 {
			err := r.deferred
			r.deferred = nil
			return 0, false, err
		}
	}
	r.pos++
	return r.pos - 1, true, nil
}

// setRow makes window row i current for batch (one of this window's; nil-safe), prefetching from it
// if needed.
func (r *readAhead) setRow(batch *hostBatch, i int, env *evalEnv, meter *costMeter) {
	if batch != nil {
		batch.setRow(i, r.rows, len(r.rows), env, meter)
	}
}

// readAheadCap is the read-ahead window size (extensibility.md §4.2.1): at most readAheadRows; on a
// metered handle at most the rows the remaining budget could pay unit (the per-row charge replay
// makes first) for, plus the one that trips it; and at most remaining (when limited), the rows the
// site can still emit.
func readAheadCap(meter *costMeter, unit int64, remaining int64, limited bool) int {
	n := readAheadRows
	if limited && remaining < int64(n) {
		n = int(max(remaining, 1))
	}
	if h, metered := meter.headroom(); metered && unit > 0 {
		if payable := max(h, 0) / unit; payable < int64(n) {
			n = int(payable) + 1
		}
	}
	return n
}

// keepSlots drops the slots whose call node keep rejects, returning nil when none is left. nil-safe.
func (b *hostBatch) keepSlots(keep func(call *rExpr) bool) *hostBatch {
	if b == nil {
		return nil
	}
	kept := b.slots[:0]
	for _, slot := range b.slots {
		if keep(slot.node) {
			kept = append(kept, slot)
		}
	}
	if len(kept) == 0 {
		return nil
	}
	b.slots = kept
	return b
}

// hostRowWindow is an in-hand site's chunk of evaluation rows built from rows it holds in another
// shape (extensibility.md §4.2.1): RETURNING's [base | other] rows, MERGE's source rows placed in
// the [target | source] layout. The batch prefetches from the window, rebuilt (and the batch reset)
// whenever the site's row leaves it. Owned by one site; never shared.
type hostRowWindow struct {
	batch *hostBatch
	// base is the site row index of rows[0].
	base int
	rows []storedRow
}

// setRow makes site row i (of n) current for the window's batch, rebuilding the window from i
// (at most hostBatchRows rows, each made by build) when i is outside it, and prefetching as needed.
// It returns the window's row i.
func (w *hostRowWindow) setRow(i, n int, build func(k int) storedRow, env *evalEnv, meter *costMeter) storedRow {
	if i < w.base || i >= w.base+len(w.rows) {
		w.base = i
		w.rows = w.rows[:0]
		for k := i; k < n && k-i < hostBatchRows; k++ {
			w.rows = append(w.rows, build(k))
		}
		w.batch.reset()
	}
	w.batch.setRow(i-w.base, w.rows, len(w.rows), env, meter)
	return w.rows[i-w.base]
}

// hostValueRun is the prefetch of one registered cast's function over a run of values in hand — a
// per-value cast loop (extensibility.md §4.2.1): the loop replays its per-value charge, guard and
// result check unchanged and takes each value's kernel outcome from the run's current chunk. A
// single-row kernel or a volatile function is never prefetched: each value is then a batch-of-one
// call. Owned by one loop; never shared.
type hostValueRun struct {
	hf *hostFuncEntry
	// db is the executing engine the kernels' contexts read the session from.
	db *engine
	// ctx is the call context, bound before each kernel call (host_context.go).
	ctx HostContext
	// noBatch is set once a prefetch's kernel used its context in a way that must happen at the
	// value's own call (hostBatchSlot.disabled): every later value is a batch-of-one call.
	noBatch bool
	// base and valid are the chunk's first value and how many values it settled (all of them, or
	// through the value the kernel reported failing).
	base, valid int
	// member maps each chunk value to its batch row, -1 for a NULL value.
	member  []int32
	col     [][]Value
	out     []Value
	results []Value
	err     error
	sc      hostCallScratch
}

func newHostValueRun(hf *hostFuncEntry, db *engine) *hostValueRun {
	return &hostValueRun{hf: hf, db: db}
}

// callOne answers value k with a batch-of-one call under a context on meter.
func (r *hostValueRun) callOne(k int, at func(int) Value, meter *costMeter) (Value, error) {
	var one [1]Value
	one[0] = at(k)
	r.ctx.bindFunc(r.hf, r.db, r.db.session.statementRng(), meter, nil, r.hf.static, false)
	out, err := r.hf.callOneIn(&r.ctx, &r.sc, one[:], r.hf.argTypes)
	if err != nil {
		return Value{}, err
	}
	return r.hf.checkResult(out)
}

// call returns the cast function's checked result for value k (non-NULL) of a run of n values, where
// at(j) reads value j. The loop passes its meter, whose headroom caps a chunk at the values it could
// pay the declared cost for, plus the one that trips it, when capped is set; the kernel's context
// charges it either way.
func (r *hostValueRun) call(k, n int, at func(int) Value, meter *costMeter, capped bool) (Value, error) {
	if !r.hf.batchable() || r.noBatch {
		return r.callOne(k, at, meter)
	}
	if k < r.base || k >= r.base+r.valid {
		r.prefetch(k, n, at, meter, capped)
		if r.noBatch {
			return r.callOne(k, at, meter)
		}
	}
	m := int(r.member[k-r.base])
	switch {
	case m < len(r.results):
		return r.hf.checkResult(r.results[m])
	case m == len(r.results) && r.err != nil:
		return Value{}, r.err
	}
	// Unreachable for a non-NULL value inside the settled chunk; answer it alone to be safe.
	return r.callOne(k, at, meter)
}

// prefetch calls the kernel once over the non-NULL values of the chunk starting at value start,
// under a speculative context; a call that uses the context sets noBatch instead.
func (r *hostValueRun) prefetch(start, n int, at func(int) Value, meter *costMeter, capped bool) {
	size := min(n-start, hostBatchRows)
	if capped && r.hf.cost > 0 {
		if headroom, metered := meter.headroom(); metered {
			if payable := max(headroom, 0) / r.hf.cost; payable < int64(size) {
				size = int(payable) + 1
			}
		}
	}
	r.base = start
	if cap(r.member) < size {
		r.member = make([]int32, size)
	}
	r.member = r.member[:size]
	if r.col == nil {
		r.col = make([][]Value, 1)
	}
	col := r.col[0][:0]
	for k := range size {
		v := at(start + k)
		if v.kind == ValNull {
			r.member[k] = -1
			continue
		}
		r.member[k] = int32(len(col))
		col = append(col, v)
	}
	r.col[0] = col
	r.results, r.err = nil, nil
	r.valid = size
	if len(col) == 0 {
		return
	}
	if cap(r.out) < len(col) {
		r.out = make([]Value, 0, size)
	}
	r.ctx.bindFunc(r.hf, r.db, r.db.session.statementRng(), meter, nil, r.hf.static, true)
	r.results, r.err = r.hf.callBatch(&r.ctx, r.col, len(col), r.out[:0], &r.sc.lanes, r.hf.argTypes)
	if r.ctx.abandoned {
		r.noBatch = true
		r.results, r.err, r.valid = nil, nil, 0
		return
	}
	if r.err != nil {
		for k, m := range r.member {
			if int(m) == len(r.results) {
				r.valid = k + 1
				break
			}
		}
	}
}
