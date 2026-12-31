package jed

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"math"
	"slices"
)

// A resident spool can hold owned blocks until a row would spill. Then
// transfer its prefix to the ordinary spool in order, before that row.
func (s *rowSpool) startTyped(r *typedReader, types []colType) {
	r.source = &typedRelation{types: types}
	s.native = r
}

func (s *rowSpool) admitTyped(size int64) (bool, error) {
	r := s.native
	if r == nil {
		return false, nil
	}
	if s.spill != nil && s.budget > 0 && (size > int64(s.budget-s.bytes) || s.charge.active() && !s.charge.tryReserveDirect(size)) {
		// Replay owns the prefix and the triggering row's admission.
		return false, s.expandTyped()
	}
	s.bytes += int(size)
	s.count++
	r.count++
	r.retained += size
	return true, nil
}

func (s *rowSpool) expandTyped() error {
	r := s.native
	s.release()
	s.native = nil
	s.bytes, s.count = 0, 0
	return r.each(s.push)
}

// A single touched text column can fill a typed spool straight from the
// overflow or compression decoder. Every other slot is logically NULL.
func (r *typedRelation) soleTextColumn(mask []bool) int {
	slot := -1
	for j := range r.types {
		if j < len(mask) && !mask[j] {
			continue
		}
		if slot >= 0 || !leafTextKey(&r.types[j]) {
			return -1
		}
		slot = j
	}
	return slot
}

// Leave inline values to readMasked. Read a packed span through the
// ordinary directory decoder so symbol tables receive the same checks.
func (n *pnode) largeTextAt(i, c int) (*unfetchedValue, error) {
	p, at := n.stored(i)
	if p == nil {
		v := n.vals[at][c]
		if v.kind == valUnfetched && v.unfetched().Form != 0 {
			return v.unfetched(), nil
		}
		return nil, nil
	}
	if p.dirs.regions[c].width != 0 {
		return nil, nil
	}
	span, ok := p.valueSpan(c, at, nil)
	if !ok || len(span) == 0 {
		return nil, nil
	}
	switch span[0] {
	case tagExternal, tagInlineComp, tagExternalComp:
		pos := 0
		v, err := readValueLazy(p.colTypes, c, span, &pos, p.cap, p.paging)
		if err != nil {
			return nil, err
		}
		return v.unfetched(), nil
	}
	return nil, nil
}

func (s *rowSpool) pushLargeText(slot int, u *unfetchedValue, m *costMeter) error {
	body, err := u.ownedLargeText()
	if err != nil {
		return err
	}
	r := s.native.source
	size := r.rowBytes() + int64(len(body))
	if (s.spill == nil || s.budget == 0) && m.queryMemoryActive() {
		if err := s.charge.reserve(m, size); err != nil {
			return err
		}
	}
	ok, err := s.admitTyped(size)
	if err != nil {
		return err
	}
	if !ok {
		// The prefix moved to scratch. Supply the triggering row once.
		row := make(storedRow, len(r.types))
		row[slot] = TextValue(string(body))
		return s.push(row)
	}
	cols, at := r.appendSlot()
	for j := range cols {
		if j == slot {
			cols[j].plainText(at)[at] = body
		} else {
			cols[j].put(at, NullValue())
		}
	}
	return nil
}

func (db *engine) typedJoinEligible(p *selectPlan, m *costMeter) bool {
	return len(p.rels) == 2 && p.phys.hashJoin != nil && !p.phys.joinPkOrdered &&
		!db.laneTools().relationsOff && (m.canBatchCosts() || !db.laneTools().ceilingOff)
}

// A retained join input can also keep opaque binary values outside
// the expression lanes, including when some columns are untouched.
func retainedBinary(t *colType) bool {
	return t.Host != nil && (t.Scalar.isClass(layoutBytes) || t.Scalar.isClass(layoutVarbytes))
}

// Borrow payloads, but give each CTE reference the same NULL slots as
// topKPruneUntouched. This applies to hash sizing, residuals and spill
// replay alike. All-NULL text needs no payload or span table.
func (r *typedRelation) maskedView(mask []bool) *typedRelation {
	if !slices.Contains(mask, false) {
		return r
	}
	view := &typedRelation{types: r.types, n: r.n, blocks: make([]typedBlock, len(r.blocks))}
	for k, b := range r.blocks {
		cols := slices.Clone(b.columns)
		for j, used := range mask {
			if used {
				continue
			}
			c := &cols[j]
			for i := range c.nulls {
				c.nulls[i] = 0xff
			}
			c.text, c.spans = nil, nil
		}
		view.blocks[k] = typedBlock{rows: b.rows, columns: cols}
	}
	return view
}

func (r *typedReader) selectedAt(pos int) bool {
	if r.selected == nil {
		return true
	}
	i := pos % typedBatchRows
	return r.selected[pos/typedBatchRows][i/64]&(uint64(1)<<(63-i%64)) != 0
}

func (db *engine) typedBlockingScan(p *selectPlan, store *tableStore, mask []bool, env *evalEnv, m *costMeter, out *rowSpool, pushed *rExpr, chain bool) leafFold {
	if len(store.colTypes) > maxTypedSlots {
		return nil
	}
	// Membership passes a selection over a sealed input. Require the
	// same grouping layout as any other join: repeated grouping-set
	// slots cannot be folded using the deduplicated master key.
	membership := membershipInput(p) != nil
	if membership && p.isAgg && !typedConsumerShape(p, env, m) {
		return nil
	}
	single := (membership || directDistinct(p) || directCountDistinct(p) || residentDecimalGroup(p, store.colTypes, env, m)) &&
		!db.laneTools().relationsOff && (m.canBatchCosts() || !db.laneTools().ceilingOff)
	if !single && !chain && !db.typedJoinEligible(p, m) {
		return nil
	}
	types := store.colTypes
	if (!single || membership) && len(mask) == len(types) && slices.Contains(mask, false) {
		types = slices.Clone(types)
		for j, used := range mask {
			if !used {
				types[j] = colType{Scalar: scalarNone}
			}
		}
	}
	var inputs typedExpressions
	// Only these slots contribute variable bytes to spool admission.
	var payload []int
	binary := false
	for j := range types {
		if types[j].Scalar == scalarNone && types[j].Host == nil && j < len(mask) && !mask[j] {
			continue
		}
		class, ok := typedValueLayout(&store.colTypes[j])
		if !ok {
			if !single && p.isAgg && len(p.groupKeys) == 0 && retainedBinary(&store.colTypes[j]) {
				binary = true
				continue
			}
			return nil
		}
		if j >= len(mask) || mask[j] {
			x := inputs.input(j, class)
			inputs.batch.columns[x.slot].host = store.colTypes[j].Host
			if class == layoutDecimal {
				inputs.batch.columns[x.slot].initDecimal(&store.colTypes[j])
			}
			if class == layoutVarbytes || class == layoutDecimal {
				payload = append(payload, x.slot)
			}
		}
	}
	reader := &typedReader{}
	if single {
		reader = bindTypedReader(p, env, types)
		if reader == nil {
			return nil
		}
	}
	out.startTyped(reader, types)
	if binary {
		return nil
	}
	var filter *leafPredicate
	if pushed != nil {
		// Bind the scan test against the same columns the join will
		// consume. Unsupported tests retain the ordinary ordered scan.
		inputs.nativeInputs = true
		var bound int64
		filter = inputs.predicate(pushed, types, mask, env, true, &bound)
		if filter == nil {
			return nil
		}
	}
	// A resident scan charges the owning spool, so a grouped hash build
	// can release its input as soon as the hash table owns the rows.
	eagerCharge := (out.spill == nil || out.budget == 0) && m.queryMemoryActive()
	return func(n *pnode, first, last int) (int, error) {
		if out.native == nil || n.packed == nil || !inputs.accepts(n.packed.dirs) {
			return 0, nil
		}
		for start := first; start < last; {
			// Leave a possible cost crossing to the ordinary visitor.
			// A poll starts a new run even on a cancellable scan.
			rows := m.stepsBeforeCheckpoint(min(typedBatchRows, last-start), costs.StorageRowRead)
			if rows == 0 {
				if m.pendingTrips(costs.StorageRowRead) {
					return start - first, nil
				}
				if err := m.Poll(); err != nil {
					return start - first, err
				}
				rows = 1
			}
			inputs.load(n.packed.dirs, start, rows)
			var keep [4]uint64
			if filter != nil {
				pb := predicateBatch{native: &inputs.batch, rows: rows}
				selectionWords(&keep, nil, rows, false)
				keep = filter.eval(&pb, &keep, rows).yes
				cost := pb.charge + inputs.batch.extra
				if pb.failed || m.pendingTrips(cost+int64(rows)*costs.StorageRowRead) {
					return start - first, nil
				}
				// A window that might spill belongs to the ordered reader
				// before we publish either the predicate or its charge.
				size := int64(selectedCount(&keep)) * out.native.source.rowBytes()
				for _, slot := range payload {
					size += inputs.batch.columns[slot].selectedPayload(rows, &keep)
				}
				if out.spill != nil && out.budget > 0 && size > int64(out.budget-out.bytes) ||
					m.queryMemoryActive() && size > m.query.limit-*m.query.used {
					return start - first, nil
				}
				db.paths.add("filter/typed", int64(rows), 0, -1)
				m.Charge(cost)
			}
			for i := range rows {
				if filter != nil && keep[i/64]&(uint64(1)<<(63-i%64)) == 0 {
					if eagerCharge {
						m.chargeStepsBeforeCheckpoint(1, costs.StorageRowRead)
					}
					continue
				}
				size := out.native.source.rowBytes()
				for _, slot := range payload {
					size += inputs.batch.columns[slot].payloadBytes(i)
				}
				ok, err := out.admitTyped(size)
				if err != nil || !ok {
					m.chargeStepsBeforeCheckpoint(i, int64(i)*costs.StorageRowRead)
					return start - first + i, err
				}
				if eagerCharge {
					m.chargeStepsBeforeCheckpoint(1, costs.StorageRowRead)
					if err := out.charge.reserve(m, size); err != nil {
						return start - first + i, err
					}
				}
				cols, at := out.native.source.appendSlot()
				for j, touched := range mask {
					if !touched {
						cols[j].put(at, NullValue())
					}
				}
				for _, in := range inputs.inputs {
					cols[in.column].transfer(at, &inputs.batch.columns[in.expr.slot], i, &out.native.source.text)
				}
			}
			if !eagerCharge {
				m.chargeStepsBeforeCheckpoint(rows, int64(rows)*costs.StorageRowRead)
			}
			start += rows
		}
		return last - first, nil
	}
}

// The same component framing and key encoders as hashJoinRowKey.
// A missing part invalidates the tuple but still charges later parts.
func (r *typedRelation) joinKey(dst []byte, pos int, indices []int, types []dataType, unit int64, m *costMeter) ([]byte, bool, error) {
	dst = dst[:0]
	present := true
	for j, index := range indices {
		if err := m.Step(); err != nil {
			return nil, false, err
		}
		c, i := r.joinSlot(pos, index)
		if c.missing(i) {
			present = false
			m.Charge(unit)
			continue
		}
		var part []byte
		switch c.class {
		case layoutVarbytes:
			if c.host == nil || !c.host.customKey() {
				// Encode into the retained build key or reusable probe
				// scratch. The frame length includes escapes and terminator.
				body := c.textAt(i)
				at := len(dst)
				dst = slices.Grow(dst, 4+len(body)+2)
				dst = appendTerminated(dst[:at+4], body)
				n := len(dst) - at - 4
				binary.BigEndian.PutUint32(dst[at:], uint32(n))
				m.Charge(unit * hashJoinWork(int64(n)))
				continue
			}
			fallthrough
		case layoutBytes:
			var err error
			part, err = encodeTypedKey(types[j], c.value(i), nil)
			if err != nil {
				return nil, false, err
			}
		case layoutDecimal:
			var buf decimalKeyBuffer
			part = buf.encode(c.words(i), c.decScale)
		case layoutBool:
			part = encodeBool(c.bit(i) != 0)
		case layoutFloat32:
			part = encodeFloat32Key(math.Float32bits(c.f32[i]))
		case layoutFloat64:
			part = encodeFloat64Key(math.Float64bits(c.f64[i]))
		default:
			// The tuple already owns space for this component. Encode
			// into it directly, including on the probe side.
			width := types[j].ScalarTy().WidthBytes()
			dst = slices.Grow(dst, 4+width)
			dst = binary.BigEndian.AppendUint32(dst, uint32(width))
			at := len(dst)
			dst = dst[:at+width]
			putIntKey(dst[at:], c.integer(i))
			m.Charge(unit * hashJoinWork(int64(width)))
			continue
		}
		m.Charge(unit * hashJoinWork(int64(len(part))))
		// Reserve the frame and payload together for a new build key.
		dst = slices.Grow(dst, 4+len(part))
		dst = binary.BigEndian.AppendUint32(dst, uint32(len(part)))
		dst = append(dst, part...)
	}
	return dst, present, nil
}

// A hash step has a logical interval for each input. A two-way driver
// occupies its own interval. A multiway prefix already spans the entire
// schema, including NULL placeholders for relations yet to be visited.
type typedHashStep struct {
	left, right *rowSpool
	lo, ro      int
	hash        *hashJoinPlan
	onIndices   []int
	prefix      bool
}

// Keep the dedicated binary reductions and positional orderings. A
// prefix consumed by another join instead needs its bound columns.
func bindHashOutput(p *selectPlan, env *evalEnv, m *costMeter, own *blockingOwner, out *rowSpool, step typedHashStep, storage *columnBuffers) *typedMatches {
	driver := physicalRelOrdinal(p, 0)
	var inputs [2]*rowSpool
	inputs[driver], inputs[1-driver] = step.left, step.right
	combinedTypes := append(append([]colType(nil), inputs[0].native.source.types...), inputs[1].native.source.types...)
	if (p.isAgg || own.projectJoin) && typedConsumerShape(p, env, m) && len(combinedTypes) <= maxTypedSlots {
		if reader := bindTypedReader(p, env, combinedTypes); reader != nil {
			if p.isAgg && reader.aggregatePositions(combinedTypes) {
				reader.source = &typedRelation{types: combinedTypes}
				out.pairs = newJoinPositions(inputs[:], driver, combinedTypes, nil, out.budget)
				out.pairs.aggregate = reader
			} else {
				out.startTyped(reader, combinedTypes)
			}
		}
	}
	if !p.isAgg && !p.hasWindow && !p.distinct && p.distinctOn == 0 && len(p.order) > 0 && directOrder(p) && nativeOrderSlots(p.order, combinedTypes) {
		out.pairs = newJoinPositions(inputs[:], driver, combinedTypes, p.order, out.budget)
	}
	on := p.joinOn(0)
	var matches *typedMatches
	if (out.native != nil || out.pairs != nil) && on != nil && len(combinedTypes) <= maxTypedSlots &&
		!slices.ContainsFunc(combinedTypes, func(t colType) bool { return retainedBinary(&t) && !typedHostSpan(&t) }) {
		matches = bindMatchPredicate(p, env, combinedTypes, step.onIndices)
		if matches != nil && !matches.initMatchBlock(combinedTypes, storage) {
			return nil
		}
	}
	return matches
}

// A match is a pair of positions. Gather payloads only after the complete
// bucket has been checked. ON still runs for every candidate, in order.
func (db *engine) joinTyped(p *selectPlan, step typedHashStep, env *evalEnv, m *costMeter, own *blockingOwner, position int) (*rowSpool, error) {
	probes, builds := step.left.native, step.right.native
	left, right := probes.source, builds.source
	probe, types := joinKeyParts(step.hash, step.lo, false)
	build, _ := joinKeyParts(step.hash, step.ro, true)
	emitLeft, _ := blockingStepKinds(p, step.onIndices)
	// A physical prefix owns its placement until this step completes.
	// Only a binary driver still needs to transfer its debit.
	budget := int64(db.session.workMem)
	var placed, released int64
	if !step.prefix {
		released = probes.retained
		placed = probes.placementBytes(len(left.types) + len(right.types))
		if placed > budget {
			return nil, nil
		}
	}
	for i, t := range types {
		if probe[i] < 0 || probe[i] >= len(left.types) || build[i] < 0 || build[i] >= len(right.types) {
			return nil, nil
		}
		if t.IsDecimal() {
			if !fixedDecimalColumn(&left.types[probe[i]]) || !fixedDecimalColumn(&right.types[build[i]]) {
				return nil, nil
			}
		} else if !(leafIntegerLayout(&left.types[probe[i]]) && leafIntegerLayout(&right.types[build[i]])) && !t.IsFloat() && !t.IsText() && !t.IsBool() &&
			!(retainedBinary(&left.types[probe[i]]) && retainedBinary(&right.types[build[i]])) {
			return nil, nil
		}
	}
	mark := m.mark()
	// Check the two monotonically growing phases before transferring
	// ownership. Neither phase evaluates SQL that can observe the account.
	if m.queryMemoryActive() {
		free := m.query.limit - mark.queryUsed
		if placed > free {
			return nil, nil
		}
		budget = min(budget, free-placed+released)
	}
	available := budget
	var buildErr error
	table := make(map[uint64][]hashJoinEntry)
	for i := range right.n {
		if !builds.selectedAt(i) {
			continue
		}
		if buildErr = m.PollStep(); buildErr != nil {
			break
		}
		key, present, err := right.joinKey(nil, i, build, types, costs.HashBuild, m)
		if err != nil {
			buildErr = err
			break
		}
		if !present {
			continue
		}
		// Logical hashRows entry [key bytea, composite build row].
		budget -= memoryEntry + 2*memoryValue + int64(len(key)) + right.sizeAt(i, nil)
		if budget < 0 {
			db.laneTools().typed.declinedBudget++
			m.rewind(mark)
			return nil, nil
		}
		h := hashJoinFNV1a(key)
		table[h] = append(table[h], hashJoinEntry{key: key, pos: i})
	}
	// Publish the two monotone phases even for an interrupted build.
	// Only completed keys entered the table. The typed sources still
	// supply immutable cells for the join and any ordered window.
	var candidates *stateCharge
	if m.queryMemoryActive() {
		join := m.stateCharge()
		defer join.releaseAll()
		if err := join.reserveDirect(placed); err != nil {
			return nil, err
		}
		if !step.prefix {
			step.left.release()
		}
		if err := join.reserveDirect(available - budget); err != nil {
			return nil, err
		}
		step.right.release()
		candidates = m.stateCharge()
		defer candidates.releaseAll()
	}
	if buildErr != nil {
		return nil, buildErr
	}
	out := own.spool()
	var matches *typedMatches
	if step.prefix {
		own.chain.start(position, out)
		matches = own.chain.steps[position].typedMatches
		if position+1 == len(own.chain.steps) || p.phys.joinSteps[position+1].hashJoin != nil {
			out.native.source.prefix = newJoinPrefix(left, right, step.ro)
		}
	} else {
		storage := takeColumnBuffers()
		defer storage.release()
		matches = bindHashOutput(p, env, m, own, out, step, storage)
	}
	// Only a fallback needs a row to evaluate ON.
	var row storedRow
	var spare storedRow
	var hitBuf []int
	var key []byte
	columnsOnly := matches != nil
	for i := range left.n {
		if !probes.selectedAt(i) {
			continue
		}
		candidates.releaseAll()
		var present bool
		var err error
		key, present, err = left.joinKey(key, i, probe, types, costs.HashProbe, m)
		if err != nil {
			return nil, err
		}
		hits := hitBuf[:0]
		if present {
			hits, err = probeTypedBucket(table[hashJoinFNV1a(key)], key, hits, m)
			// The cursor consumes successive windows. Keep the whole
			// backing buffer for the next probe, even after a spill.
			hitBuf = hits
		}
		matched := false
		if candidates != nil && len(hits) > 0 {
			// A bucket is smaller than its resident hash table, but the
			// growing output may leave too little query memory for it.
			// A crossing still owes the admitted prefix, before any ON.
			var size int64
			for _, j := range hits {
				size += right.sizeAt(j, nil)
			}
			if !candidates.tryReserveDirect(size) {
				columnsOnly = false
				matched, err = db.spilledProbe(p, env, m, left, i, right, hits, step, out, err)
				hits = hits[:0]
			}
		}
		if err != nil {
			return nil, err
		}
		if len(hits) == 0 && !emitLeft {
			continue
		}
		if matches != nil && len(hits) > typedBatchRows {
			db.laneTools().typed.multiWindowProbes++
		}
		// A batch may still trap in the residual. Leave that chunk and
		// its suffix to the ordered evaluator at the first failed probe.
		for matches != nil && len(hits) > 0 {
			n := min(len(hits), typedBatchRows)
			kept, ok, err := matches.emit(left, i, right, hits[:n], step.lo, step.ro, out, m)
			if err != nil {
				return nil, err
			}
			if !ok {
				db.laneTools().typed.replayed++
				break
			}
			matched = matched || kept
			hits = hits[n:]
		}
		if len(hits) == 0 {
			if matched || !emitLeft {
				continue
			}
			if out.hasPrefix() {
				if err := out.pushPrefix(left, i, right, -1, step.ro); err != nil {
					return nil, err
				}
				continue
			}
			if out.pairs != nil {
				if err := out.pushPair(i, -1); err != nil {
					return nil, err
				}
				continue
			}
			if out.native != nil {
				ok, err := out.appendUnmatched(left, i, logicalJoinRowWidth(p)-len(left.types))
				if err != nil {
					return nil, err
				}
				if ok {
					continue
				}
			}
		}
		columnsOnly = false
		if row == nil {
			row = make(storedRow, logicalJoinRowWidth(p))
		}
		left.readInto(i, row[step.lo:])
		for _, j := range hits {
			if err := m.PollStep(); err != nil {
				return nil, err
			}
			right.readInto(j, row[step.ro:])
			ok, err := p.testJoinStep(step.onIndices, row, env, m)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			if err := step.pushOrdered(out, i, j, row, &spare); err != nil {
				return nil, err
			}
			matched = true
		}
		if !matched && emitLeft {
			for j := range right.types {
				row[step.ro+j] = NullValue()
			}
			if err := step.pushOrdered(out, i, -1, row, &spare); err != nil {
				return nil, err
			}
		}
	}
	step.left.close()
	step.right.close()
	if columnsOnly {
		if out.native != nil {
			db.paths.add("join/typed", out.count, 0, -1)
		} else if out.pairs != nil && out.pairs.aggregate != nil {
			db.paths.add("join/typed", int64(len(out.pairs.pairs)), 0, -1)
		}
	}
	db.laneTools().typed.joined++
	return out, nil
}

// The probe key bounds the work of every comparison, even if a hash
// collision has a shorter stored key. Settle at most one batch at a time.
// A boundary step still checks cancellation and cost before comparing.
func probeTypedBucket(entries []hashJoinEntry, key []byte, hits []int, m *costMeter) ([]int, error) {
	unit := costs.HashProbe * hashJoinWork(int64(len(key)))
	for len(entries) > 0 {
		n := m.stepsBeforeCheckpoint(min(len(entries), typedBatchRows), unit)
		if n == 0 {
			ok, err := probeEntry(&entries[0], key, m)
			if err != nil {
				return hits, err
			}
			if ok {
				hits = append(hits, entries[0].pos)
			}
			entries = entries[1:]
			continue
		}
		var work int64
		for _, entry := range entries[:n] {
			work += hashJoinWork(int64(min(len(entry.key), len(key))))
			if bytes.Equal(entry.key, key) {
				hits = append(hits, entry.pos)
			}
		}
		m.chargeStepsBeforeCheckpoint(n, work*costs.HashProbe)
		entries = entries[n:]
	}
	return hits, nil
}

// Materialize only this probe's rejected candidate spool. Keep the
// original ordinals for the ordered output and charge ON after the
// entire bucket has been collected, as in blockingJoinSteps.
func (db *engine) spilledProbe(p *selectPlan, env *evalEnv, m *costMeter, left *typedRelation, pos int, right *typedRelation, hits []int, step typedHashStep, out *rowSpool, probeErr error) (bool, error) {
	spool := newRowSpool(db)
	defer spool.close()
	for _, j := range hits {
		if err := spool.push(right.blocks[j/typedBatchRows].row(j % typedBatchRows)); err != nil {
			return false, err
		}
	}
	if probeErr != nil {
		return false, probeErr
	}
	row := make(storedRow, logicalJoinRowWidth(p))
	left.readInto(pos, row[step.lo:])
	var spare storedRow
	matched := false
	err := spool.each(func(build storedRow) error {
		j := hits[0]
		hits = hits[1:]
		if err := m.PollStep(); err != nil {
			return err
		}
		copy(row[step.ro:], build)
		if ok, err := p.testJoinStep(step.onIndices, row, env, m); err != nil || !ok {
			return err
		}
		matched = true
		return step.pushOrdered(out, pos, j, row, &spare)
	})
	return matched, err
}

// A LEFT join always drives from the first relation. Preserve its
// original slots and append NULLs, even when ON rejected a whole bucket.
// If this row triggers spill, the ordinary emitter owns it.
func (s *rowSpool) appendUnmatched(left *typedRelation, pos, padding int) (bool, error) {
	size := left.joinSize(pos) + int64(padding)*memoryValue
	if ok, err := s.admitTyped(size); !ok || err != nil {
		return false, err
	}
	dst, at := s.native.source.appendSlot()
	for j := range left.types {
		c, i := left.joinSlot(pos, j)
		dst[j].copySlot(at, c, i)
	}
	for j := len(left.types); j < len(dst); j++ {
		dst[j].put(at, NullValue())
	}
	return true, nil
}

func (r *typedRelation) readInto(pos int, row storedRow) {
	if p := r.prefix; p != nil {
		positions := p.positions(pos)
		for j, col := range p.columns {
			c, i := col.at(positions)
			row[j] = c.value(i)
		}
		return
	}
	b := &r.blocks[pos/typedBatchRows]
	for j := range b.columns {
		row[j] = b.columns[j].value(pos % typedBatchRows)
	}
}

func (s *rowSpool) hasPrefix() bool { return s.native != nil && s.native.source.prefix != nil }

func (step *typedHashStep) pushOrdered(s *rowSpool, probe, build int, row storedRow, spare *storedRow) error {
	if s.hasPrefix() {
		return s.pushPrefix(step.left.native.source, probe, step.right.native.source, build, step.ro)
	}
	return s.pushMatch(probe, build, row, spare)
}

func (s *rowSpool) pushMatch(probe, build int, row storedRow, spare *storedRow) error {
	if s.pairs != nil {
		return s.pushPair(probe, build)
	}
	if s.native != nil {
		if ok, err := s.admitTyped(memRowBytes(row)); err != nil {
			return err
		} else if ok {
			s.native.source.appendRow(row)
			return nil
		}
	}
	if s.file != nil || len(row) == 0 {
		return s.push(row) // serialized before the scratch row is reused
	}

	// Give each resident match a private slice. Grow with observed
	// matches, up to 512 values per allocation (or one wide row).
	n := len(row)
	if len(*spare) < n {
		rows := min(int(s.count)+1, max(1, 512/n))
		*spare = make(storedRow, rows*n)
	}
	dst := (*spare)[:n:n]
	*spare = (*spare)[n:]
	copy(dst, row)
	return s.push(dst)
}

// Recheck ON with the same native predicate used by WHERE. Gather one
// probe's matching build ordinals into logical FROM order, even when
// the physical driver is the second relation.
type typedMatches struct {
	typedExpressions
	input             typedBlock
	payload           []int
	on                *leafPredicate
	integerPair       bool
	bound             int64
	onInputs, touched [maxTypedSlots]bool
}

func bindMatchPredicate(p *selectPlan, env *evalEnv, types []colType, onIndices []int) *typedMatches {
	x := &typedMatches{}
	x.nativeInputs, x.borrowInputs = true, true
	mask := p.joinMask()
	for _, k := range onIndices {
		on := p.joinOn(k)
		if on == nil {
			continue
		}
		test := x.predicate(on, types, mask, env, true, &x.bound)
		if test == nil {
			return nil
		}
		// A reordered step can own several ON trees. Short-circuit
		// between them without introducing a charge for a SQL AND.
		if x.on != nil {
			test = &leafPredicate{kind: reAnd, left: x.on, right: test, filterAnd: true}
		}
		x.on = test
	}
	x.bound += x.branchBound
	for i := range types {
		x.touched[i] = i >= len(mask) || mask[i]
	}
	for _, in := range x.inputs {
		x.onInputs[in.column] = true
	}
	// Require the entire predicate to compare the two inputs themselves.
	// An expression over the same columns may have extra work or traps.
	if x.on != nil && x.on.kind == reCompare && len(x.inputs) == 2 {
		test := x.on.computed
		x.integerPair = test != nil && test.left == x.inputs[0].expr && test.right == x.inputs[1].expr &&
			layoutClasses[x.batch.columns[test.left.slot].class].integer &&
			layoutClasses[x.batch.columns[test.right.slot].class].integer
	}
	return x
}

func (x *typedMatches) initMatchBlock(types []colType, storage *columnBuffers) bool {
	x.input.columns = make([]batchColumn, len(types))
	for i, t := range types {
		// Unused slots are NULL in every input row. Keep that width
		// for output and spill without gathering the same NULLs again.
		if !x.touched[i] {
			c := &x.input.columns[i]
			for j := range c.nulls {
				c.nulls[j] = 0xff
			}
			continue
		}
		if !initBlockColumns(x.input.columns[i:i+1], types[i:i+1], false, storage) {
			return false
		}
		if t.DecSlot != 0 || x.input.columns[i].class == layoutVarbytes {
			x.payload = append(x.payload, i)
		}
	}
	return true
}

// Position output needs only ON's columns. Aggregate output also
// copies the surviving payloads from this block.
func (x *typedMatches) gather(left *typedRelation, pos int, right *typedRelation, hits []int, lo, ro int, onlyON bool) {
	b := &x.input
	needed := &x.touched
	if onlyON {
		needed = &x.onInputs
	}
	for j := range left.types {
		if !needed[lo+j] || lo+j >= ro && lo+j < ro+len(right.types) {
			continue
		}
		src, i := left.joinSlot(pos, j)
		col := &b.columns[lo+j]
		clear(col.nulls[:])
		for at := range hits {
			col.copySlot(at, src, i)
		}
	}
	for j := range right.types {
		if needed[ro+j] {
			right.gatherColumn(&b.columns[ro+j], j, hits)
		}
	}
}

func (x *typedMatches) emit(left *typedRelation, pos int, right *typedRelation, hits []int, lo, ro int, out *rowSpool, m *costMeter) (bool, bool, error) {
	b := &x.input
	b.rows = len(hits)
	x.gather(left, pos, right, hits, lo, ro, out.pairs != nil || out.hasPrefix())
	if len(x.spanPairs) != 0 && x.windowTrips(m, 0) {
		return false, false, nil
	}
	keep, units, ok := x.selection()
	// Nothing has been published for these candidates. At a crossing
	// evaluate them in order so partial output, traps and spills agree.
	if !ok || m.pendingTrips(units) {
		return false, false, nil
	}
	m.Charge(units)
	for i := range hits {
		if err := m.PollStep(); err != nil {
			return false, false, err
		}
		if keep[i/64]&(uint64(1)<<(63-i%64)) == 0 {
			continue
		}
		if out.pairs != nil || out.hasPrefix() {
			var err error
			if out.pairs != nil {
				err = out.pushPair(pos, hits[i])
			} else {
				err = out.pushPrefix(left, pos, right, hits[i], ro)
			}
			if err != nil {
				return false, false, err
			}
			if out.pairs == nil && !out.hasPrefix() && i+1 < len(hits) {
				// The prefix spilled. Restore complete rows for the suffix
				// without rechecking the predicate.
				x.gather(left, pos, right, hits, lo, ro, false)
			}
			continue
		}
		if err := x.retain(out, i, m, false); err != nil {
			return false, false, err
		}
	}
	return selectedCount(&keep) > 0, true, nil
}

// A comparison of two variable columns has no fixed per-row bound.
// Before examining a window of possibly large bodies, use their lengths
// alone. The shorter byte count also bounds the text code-point cost.
func (x *typedMatches) windowTrips(m *costMeter, unit int64) bool {
	headroom, limited := m.headroom()
	if !limited {
		return false
	}
	n := x.input.rows
	charge := int64(n) * (unit + x.bound)
	for _, pair := range x.spanPairs {
		a, b := &x.input.columns[pair[0]], &x.input.columns[pair[1]]
		for i := range n {
			width := min(len(a.textAt(i)), len(b.textAt(i)))
			charge += costs.VarlenCompare * int64(max(0, width-1))
		}
	}
	return charge >= headroom
}

// Match windows and their downstream columns have the same logical
// layout whether candidates came from a hash bucket or an inner probe.
func (x *typedMatches) selection() ([4]uint64, int64, bool) {
	if x.input.rows == 1 && x.integerPair {
		// Read the candidate in place. NULL still pays the comparison
		// charge and, like FALSE, cannot pass ON.
		a := &x.input.columns[x.inputs[0].column]
		b := &x.input.columns[x.inputs[1].column]
		var keep [4]uint64
		if !a.missing(0) && !b.missing(0) && typedMatch(x.on.computed.op, cmp.Compare(a.integer(0), b.integer(0))) {
			keep[0] = 1 << 63
		}
		return keep, x.on.charge, true
	}
	x.loadBlock(&x.input)
	pb := predicateBatch{native: &x.batch, rows: x.input.rows}
	var active [4]uint64
	selectionWords(&active, nil, pb.rows, false)
	if x.on == nil {
		return active, 0, true
	}
	keep := x.on.eval(&pb, &active, pb.rows).yes
	return keep, pb.charge + x.batch.extra, !pb.failed
}

func (x *typedMatches) retain(out *rowSpool, i int, m *costMeter, eager bool) error {
	b := &x.input
	size := memoryRow + int64(len(b.columns))*memoryValue
	for _, j := range x.payload {
		size += b.columns[j].payloadBytes(i)
	}
	if eager {
		if err := m.reserveQuery(size); err != nil {
			return err
		}
	}
	if ok, err := out.admitTyped(size); err != nil {
		return err
	} else if !ok {
		return out.push(b.row(i))
	}
	dst, at := out.native.source.appendSlot()
	for j := range dst {
		dst[j].copySlot(at, &b.columns[j], i)
	}
	return nil
}
