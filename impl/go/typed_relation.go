package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
	"slices"
)

// A relationBuffer owns one materialized result. Its columns are dense
// in result order, independent of scratch or page lifetimes. A CTE may have
// many readers, so neither its columns nor its row slice is filtered in place.
type relationBuffer struct {
	rows   []storedRow
	native *typedRelation
}

type typedRelation struct {
	prefix  *joinPrefix // non-nil only between physical hash steps
	types   []colType
	blocks  []typedBlock
	text    retainedText
	n       int
	storage *columnBuffers // optional, borrowed from the producer or join chain
}

// Borrowed and owned results use the same resolved layouts.
func batchSchema(p *selectPlan, roots []*typedExpr, decimal func(int) (uint8, int16)) []colType {
	types := p.columnTypes
	if len(types) == 0 || len(types) > maxTypedSlots {
		return nil
	}
	out := make([]colType, len(types))
	for i, t := range types {
		if roots != nil && roots[i] == nil {
			out[i].Scalar = scalarNone // unused, retain the original slot numbering
			continue
		}
		slot, ok := batchExpressionType(t)
		if !ok {
			return nil
		}
		out[i] = slot
		if slot.Scalar.isClass(layoutDecimal) {
			out[i].DecSlot, out[i].DecScale = decimal(i)
			if out[i].DecSlot == 0 {
				return nil
			}
			continue
		}
		if _, ok := typedValueLayout(&out[i]); !ok {
			return nil
		}
	}
	return out
}

func (r *typedRelation) rowBytes() int64 {
	return memoryRow + int64(len(r.types))*memoryValue
}

// A retained value must survive reuse of the producer's row or page.
func (r *typedRelation) put(dst *batchColumn, at int, v Value) {
	if dst.class == layoutVarbytes && !v.IsNull() {
		r.text.store(dst, at, []byte(v.str()))
	} else {
		dst.put(at, v)
	}
}

func (r *typedRelation) slot(pos, j int) (*batchColumn, int) {
	return &r.blocks[pos/typedBatchRows].columns[j], pos % typedBatchRows
}

func (r *typedRelation) admitLast(m *costMeter) error {
	if !m.queryMemoryActive() {
		return nil
	}
	return m.reserveQuery(r.sizeAt(r.n-1, nil))
}

func (r *typedRelation) sizeAt(pos int, mask []bool) int64 {
	n := r.rowBytes()
	for j := range r.types {
		if (r.types[j].Scalar.IsText() || r.types[j].Scalar.IsDecimal() || retainedBinary(&r.types[j])) && (j >= len(mask) || mask[j]) {
			c, i := r.slot(pos, j)
			n += c.payloadBytes(i)
		}
	}
	return n
}

func (r *typedRelation) measure(mask []bool, selected [][4]uint64) int64 {
	var total int64
	for k := range r.blocks {
		var active *[4]uint64
		if selected != nil {
			active = &selected[k]
		}
		total += r.measureBlock(k, mask, active)
	}
	return total
}

func (r *typedRelation) measureBlock(k int, mask []bool, active *[4]uint64) int64 {
	b := &r.blocks[k]
	n := b.rows
	if active != nil {
		n = selectedCount(active)
	}
	total := int64(n) * r.rowBytes()
	for j := range b.columns {
		c := &b.columns[j]
		if c.class != layoutVarbytes && c.class != layoutDecimal && c.binary == nil || j < len(mask) && !mask[j] {
			continue
		}
		total += c.selectedPayload(b.rows, active)
	}
	return total
}

// The producer, each reader and each alias own their logical payload.
// Complete compact blocks already know that sum. Filtered views can
// measure just the selected positions without constructing any Values.
func (c *batchColumn) selectedPayload(rows int, active *[4]uint64) int64 {
	if c.spans != nil && (active == nil || selectedCount(active) == rows) {
		return c.spans.payload
	}
	var size int64
	if active == nil {
		for i := range rows {
			size += c.payloadBytes(i)
		}
		return size
	}
	for j, w := range active {
		for ; w != 0; w &= w - 1 {
			size += c.payloadBytes(j*64 + 63 - bits.TrailingZeros64(w))
		}
	}
	return size
}

func (r *typedRelation) writableBlock() *typedBlock {
	if r.n%typedBatchRows == 0 {
		b := typedBlock{columns: make([]batchColumn, len(r.types))}
		initBlockColumns(b.columns, r.types, true, r.storage)
		r.blocks = append(r.blocks, b)
	}
	return &r.blocks[len(r.blocks)-1]
}

// Reserve the contiguous prefix that fits in this block.
func (r *typedRelation) appendRun(rows int) ([]batchColumn, int, int) {
	b := r.writableBlock()
	at := b.rows
	n := min(rows, typedBatchRows-at)
	r.n += n
	b.rows += n
	return b.columns, at, n
}

func (r *typedRelation) appendSlot() ([]batchColumn, int) {
	b := r.writableBlock()
	at := b.rows
	r.n++
	b.rows++
	return b.columns, at
}

func (r *typedRelation) appendRow(row []Value) {
	cols, i := r.appendSlot()
	for j, v := range row {
		r.put(&cols[j], i, v)
	}
}

func (dst *batchColumn) copySlot(at int, src *batchColumn, i int) {
	dst.transfer(at, src, i, nil)
}

// A nil buffer borrows the source span. An integer constant may occupy
// a wider scratch slot than the SQL result.
func (dst *batchColumn) transfer(at int, src *batchColumn, i int, own *retainedText) {
	if src.missing(i) {
		dst.nulls[at/8] |= 0x80 >> (at % 8)
		if dst.text != nil {
			dst.text[at] = nil
		}
		return
	}
	switch dst.class {
	case layoutBytes:
		dst.binary[at] = src.binary[i]
	case layoutVarbytes:
		if own != nil {
			own.store(dst, at, src.textAt(i))
		} else {
			dst.borrowText(at, src, i)
		}
	case layoutDecimal:
		if dst.decimals != nil {
			dst.decimals[at] = src.decimals[i]
		} else {
			dst.putWords(at, src.words(i))
		}
	case layoutBool:
		dst.putBool(at, src.bit(i) != 0)
	case layoutInt16:
		dst.i16[at] = int16(src.integer(i))
	case layoutInt32:
		dst.i32[at] = int32(src.integer(i))
	case layoutInt64:
		dst.i64[at] = src.integer(i)
	case layoutFloat32:
		dst.f32[at] = src.f32[i]
	case layoutFloat64:
		dst.f64[at] = src.f64[i]
	}
}

func (b *typedBlock) row(i int) storedRow {
	row := make(storedRow, len(b.columns))
	for j := range row {
		row[j] = b.columns[j].value(i)
	}
	return row
}

func (r relationBuffer) count() int {
	if r.native != nil {
		return r.native.n
	}
	return len(r.rows)
}

func (r relationBuffer) row(i int) storedRow {
	if r.native == nil {
		return r.rows[i]
	}
	return r.native.blocks[i/typedBatchRows].row(i % typedBatchRows)
}

func (r relationBuffer) expand() []storedRow {
	if r.native == nil {
		return r.rows
	}
	rows := make([]storedRow, r.native.n)
	for i := range rows {
		rows[i] = r.row(i)
	}
	return rows
}

func (r relationBuffer) bytes(acct queryAccount) int64 {
	if r.native != nil {
		return r.native.measure(nil, nil)
	}
	return measureRows(acct, r.rows)
}

// A reference owes the entire CTE scan before admission of its own
// relation buffer. Only touched variable-width slots contribute payload bytes.
func (r relationBuffer) readCTE(m *costMeter, mask []bool) (int64, error) {
	for left := r.count(); left > 0; {
		n, err := m.chargeFixedRun(left, costs.CteScanRow)
		if err != nil {
			return 0, err
		}
		left -= n
	}
	if r.native != nil {
		// The reader also needs this size for the resident spool budget.
		// Only a failed reservation needs the peak of the admitted prefix.
		size := r.native.measure(mask, nil)
		if !m.query.tryReserve(size) {
			for i := range r.native.n {
				if err := m.reserveQuery(r.native.sizeAt(i, mask)); err != nil {
					return 0, err
				}
			}
		}
		return size, nil
	}
	if m.queryMemoryActive() {
		for _, row := range r.rows {
			if err := m.admitRowMasked(row, mask); err != nil {
				return 0, err
			}
		}
	}
	return 0, nil
}

// A completed grouping or sort may also publish owned blocks. Its blocking
// phases and spill decisions still run before result admission.
func (db *engine) relationSchema(q *queryPlan, ctes *cteCtx) []colType {
	if db.laneTools().relationsOff {
		return nil
	}
	if q.setop != nil {
		return db.unionSchema(q.setop, ctes)
	}
	p := q.sel
	if p == nil ||
		len(p.rels) != 1 && !joinProjection(p) || p.rels[0].srf != nil || p.hasWindow || p.distinctOn != 0 ||
		p.isAgg && len(p.groupKeys) == 0 || p.distinct && !directDistinct(p) {
		return nil
	}
	// A whole-key lookup or a one-row window cannot amortize a block.
	if p.limit != nil && *p.limit <= 1 {
		return nil
	}
	if b := p.phys.relBounds[0]; b != nil && b.pk != nil && len(b.pk.eqCols) == b.pk.memberCount && len(b.pk.rangeTerms) == 0 {
		return nil
	}
	var inputs []colType
	types := batchSchema(p, nil, func(i int) (uint8, int16) {
		if i >= len(p.projections) {
			return 0, 0
		}
		e := p.projections[i]
		if e.kind == reColumn && i < len(p.columnDecls) {
			tm := p.columnDecls[i].typmod
			if width := decimalWidthOfTypmod(tm); width != 0 {
				return width, tm.Decimal.Scale
			}
		}
		if p.isAgg || e.kind != reColumn && !decimalExpression(e) {
			return 0, 0
		}
		if inputs == nil {
			rel := &p.rels[0]
			if len(p.rels) > 1 {
				// A join column's ordinal spans both inputs. Keep the
				// declared scale above or decline an unknown layout.
				return 0, 0
			}
			if rel.derived != nil || rel.cte != nil {
				inputs, _, _ = db.typedSource(rel, ctes)
			} else if store := db.lkpStoreScoped(rel.db, rel.tableName); store != nil {
				inputs = store.colTypes
			}
		}
		return retainedDecimal(e, inputs)
	})
	if types == nil {
		db.laneTools().typed.declinedLayout++
	}
	return types
}

func (db *engine) execRelation(q *queryPlan, outer []storedRow, params []Value, ctes cteCtx, materialized bool) (relationBuffer, int64, error) {
	types := db.relationSchema(q, &ctes)
	if types == nil {
		r, err := db.execQueryPlan(q, outer, params, ctes)
		db.laneTools().typed.materializedRows += uint64(len(r.rows))
		db.paths.add("project/row", int64(len(r.rows)), int64(len(r.rows)), -1)
		return relationBuffer{rows: rowsFromValues(r.rows)}, r.cost, err
	}
	dest := &typedRelation{types: types}
	if materialized {
		dest.storage = takeColumnBuffers()
	}
	return db.execTypedRelation(q, dest, outer, params, ctes, nil)
}

// A single aggregate reader may own a selection over a sealed input.
// Other callers need a dense result that supports random row access.
func (db *engine) execTypedRelation(q *queryPlan, dest *typedRelation, outer []storedRow, params []Value, ctes cteCtx, reader *typedReader) (relationBuffer, int64, error) {
	cost, err := db.appendQuery(q, dest, outer, params, ctes, reader)
	if err != nil {
		return relationBuffer{}, 0, err
	}
	db.laneTools().relations++
	if reader != nil && reader.selected != nil {
		db.laneTools().typed.forwardedBlocks += uint64(len(dest.blocks))
	} else {
		db.laneTools().typed.materializedBlocks += uint64(len(dest.blocks))
	}
	return relationBuffer{native: dest}, cost, nil
}

func (db *engine) appendSelect(p *selectPlan, dest *typedRelation, outer []storedRow, params []Value, ctes cteCtx, reader *typedReader) (int64, error) {
	if len(p.phys.existence) != 0 {
		defer p.closeExistenceJoins()
	}
	// Scans can prefill arm before returning. Pull emitters instead
	// write directly to dest, including any widening of integer slots.
	startRows := dest.n
	arm := dest.scanTarget(p)
	rng, m := db.session.statementRng(), db.session.newMeter()
	em, err := db.execSelectEmit(p, outer, params, ctes, rng, m, arm)
	if err != nil {
		return 0, err
	}
	switch em.mode {
	case emitPipeline:
		_, err = em.pipeline.drain(dest)
	case emitTyped:
		if em.identity {
			em.typed.release(m)
		}
		err = em.typed.drain(dest, m, em.end, reader)
		if err == nil && joinProjection(p) {
			db.paths.add("project/typed", em.end, 0, -1)
		}
	case emitColumnar:
		// The gather filled arm directly. Hold its distinct-column charge
		// until the output rows have been admitted in order.
		err = arm.admitProjection(m)
		em.colCharge.releaseAll()
	default:
		// Streaming scans have already filled arm. A producer without a
		// native drive can still feed a typed parent through this bridge.
		var rows [][]Value
		rows, err = em.drainEager(db, p, outer, params, ctes, rng, m)
		if len(rows) > 0 && joinProjection(p) {
			db.paths.add("project/row", int64(len(rows)), int64(len(rows)), -1)
		}
		for _, row := range rows {
			dest.appendRow(row)
		}
	}
	if err != nil {
		return 0, err
	}
	if arm != dest && arm.n != 0 {
		dest.appendDense(arm, nil)
	}
	if db.explainActual != nil && selectActualRootNode(p) == "Limit" {
		n := dest.n - startRows
		if reader != nil && reader.selected != nil {
			n = reader.count
		}
		db.explainActual.output("Limit", int64(n))
	}
	db.explainActual.recordParent(selectActualRootNode(p), m.Accrued)
	return m.Accrued, nil
}

// A bare gather has no LIMIT or OFFSET. Its entire output is already
// sealed, so a block that fits both budgets can enter the result at once.
// Keep the ordinary order in a block containing a poll or a failed reserve.
func (r *typedRelation) admitProjection(m *costMeter) error {
	for k := range r.blocks {
		n := r.blocks[k].rows
		if m.stepsBeforeCheckpoint(n, costs.RowProduced) == n &&
			(!m.queryMemoryActive() || m.query.tryReserve(r.measureBlock(k, nil, nil))) {
			m.chargeStepsBeforeCheckpoint(n, int64(n)*costs.RowProduced)
			continue
		}
		for i := range n {
			if err := m.Step(); err != nil {
				return err
			}
			m.Charge(costs.RowProduced)
			if err := m.Guard(); err != nil {
				return err
			}
			if m.queryMemoryActive() {
				if err := m.reserveQuery(r.sizeAt(k*typedBatchRows+i, nil)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// typedReader owns a separate bitmap per block. Expressions borrow
// immutable source slices for one block at a time.
type typedReader struct {
	source         *typedRelation
	selected       [][4]uint64
	count          int
	retained       int64 // logical bytes before slicing the projection window
	filterInputs   uint8 // prefix of inputs bound for WHERE or HAVING (at most maxTypedSlots)
	copyFilter     bool  // a bounded WHERE keeps its input until the new spool is complete
	distinctCounts uint8 // grouped integer COUNT(DISTINCT) operands (at most maxTypedSlots)
	typedExpressions
	filter   *leafPredicate
	roots    []*typedExpr
	mixed    *mixedProjection
	operands []colType
	consumer *aggregateConsumer
	countKey *rExpr
	extrema  *pendingReductions
	cost     int64
	plan     *selectPlan
	env      *evalEnv
}

func (r *typedExpressions) loadBlock(b *typedBlock) {
	r.loadInputs(b, r.inputs)
}

func (r *typedExpressions) loadInputs(b *typedBlock, inputs []typedInput) {
	r.batch.rows = b.rows
	if r.batch.text != nil {
		r.batch.text.reset(nil, 0)
	}
	r.batch.extra = 0
	for _, in := range inputs {
		r.batch.columns[in.expr.slot] = b.columns[in.column]
	}
}

// Logical payload of the selected positions, excluding the fixed value slots.
func (r *typedReader) columnPayload(j int) int64 {
	t := &r.source.types[j]
	if !t.Scalar.isClass(layoutVarbytes) && !t.Scalar.IsDecimal() {
		return 0
	}
	var n int64
	for k := range r.source.blocks {
		b := &r.source.blocks[k]
		var active *[4]uint64
		if r.selected != nil {
			active = &r.selected[k]
		}
		n += b.columns[j].selectedPayload(b.rows, active)
	}
	return n
}

// Pushed predicates in the body already ran. A sort operates on a
// private vector of source ordinals after the complete filter pass.
func (db *engine) readTyped(p *selectPlan, env *evalEnv, m *costMeter) (*typedReader, error) {
	if db.laneTools().relationsOff ||
		len(p.rels) != 1 || p.rels[0].lateral || p.hasWindow && !directRowNumber(p) || p.distinctOn != 0 ||
		p.whereContradiction() || !typedConsumerShape(p, env, m) ||
		p.distinct && !directDistinct(p) || !m.canBatchCosts() && !db.meteredRelationReader(p, env) {
		db.laneTools().typed.declinedShape++
		return nil, nil
	}
	rel := p.rels[0]
	if rel.cte == nil && rel.derived == nil {
		if ib := p.aggregateRange(); ib != nil && !db.boundedBlockingEligible(p) {
			out, err := db.typedIndexRange(p, ib, env, m)
			if out == nil || err != nil {
				return nil, err
			}
			return out.native, nil
		}
		if db.spill != nil || rel.srf != nil || p.phys.relBounds[0].needsEagerScan() {
			return nil, nil
		}
		out, err := db.scanBlockingBase(p, 0, env, m, newRowSpool(db), true, false)
		if out == nil || err != nil {
			return nil, err
		}
		return out.native, nil
	}
	return db.readTypedInput(p, 0, env, m)
}

// The producer finishes before the parent starts filtering. A crossing
// can be resolved from its sealed input without repeating that work.
func (db *engine) meteredRelationReader(p *selectPlan, env *evalEnv) bool {
	return !db.laneTools().ceilingOff && (p.rels[0].cte == nil && p.rels[0].derived == nil || p.rels[0].sealedInput(&env.ctes)) &&
		discardSafe(p.filter) && !observesGroupAccount(p.filter) && residentGroupExpressions(p)
}

// Resolve the same producer when checking a projection chain and when
// binding its reader. A pushed predicate may have replanned this reference.
func (rel *planRel) typedProducer(ctes *cteCtx) (*queryPlan, *typedRelation) {
	if rel.cte == nil {
		return rel.derived, nil
	}
	i := *rel.cte
	switch ctes.modes[i] {
	case cteMaterialize:
		return nil, ctes.buffers[i].native
	case cteInline:
		if rel.derived != nil {
			return rel.derived, nil
		}
		return &ctes.bindings[i].plan, nil
	}
	return nil, nil
}

// Inspect an inline body or an existing CTE buffer without running the
// producer. Output layout inference and reader binding must agree.
func (db *engine) typedSource(rel *planRel, ctes *cteCtx) ([]colType, *queryPlan, relationBuffer) {
	body, native := rel.typedProducer(ctes)
	if native != nil {
		return native.types, nil, relationBuffer{native: native}
	}
	if body == nil {
		return nil, nil, relationBuffer{}
	}
	return db.relationSchema(body, ctes), body, relationBuffer{}
}

// Bind before executing the producer or charging a CTE scan. A decline
// must leave the ordinary materializer free to read this reference once.
func (db *engine) readTypedInput(p *selectPlan, ordinal int, env *evalEnv, m *costMeter) (*typedReader, error) {
	rel := p.rels[ordinal]
	mask := p.relMasks[ordinal]
	types, body, buf := db.typedSource(&rel, &env.ctes)
	if types == nil {
		return nil, nil
	}
	_, pushed := p.pushedFilter(ordinal)
	var r *typedReader
	if len(p.rels) == 1 {
		if pushed != nil {
			return nil, nil
		}
		r = bindTypedReader(p, env, types)
	} else {
		// A join input sees just its relation-local filter. Bind the
		// post-join predicate and outputs later against the combined schema.
		r = &typedReader{plan: p, env: env}
		r.nativeInputs = true
		if pushed != nil && (m.queryMemoryActive() && observesGroupAccount(pushed) || !r.bindFilter(pushed, types, mask)) {
			return nil, nil
		}
	}
	if r == nil {
		db.laneTools().typed.declinedExpression++
		return nil, nil
	}
	if buf.native != nil {
		var err error
		r.retained, err = buf.readCTE(m, mask)
		if err != nil {
			return nil, err
		}
	} else {
		outer := env.outer
		if rel.cte != nil {
			outer = env.ctes.outers[*rel.cte]
		}
		db.explainActual.beginBody(ordinal)
		var consumer *typedReader
		if len(p.rels) == 1 && p.isAgg && r.countKey == nil {
			consumer = r
		}
		result, cost, err := db.execTypedRelation(body, &typedRelation{types: types}, outer, env.params, env.ctes, consumer)
		if err != nil {
			return nil, err
		}
		m.chargeNested(cost)
		buf = result
		if r.selected == nil {
			r.retained = buf.native.measure(mask, nil)
			if m.queryMemoryActive() {
				m.releaseQuery(buf.native.measure(nil, nil) - r.retained)
			}
		}
	}
	if r.branchBound != 0 {
		db.laneTools().typed.conditional++
	}
	r.source = buf.native
	if r.selected == nil {
		r.count = r.source.n
	}
	scanned := r.count
	if pushed != nil {
		// A pushed CTE predicate cannot observe the account here.
		// Release rejected rows together under this reference's mask.
		r.copyFilter = m.queryMemoryActive()
		if err := r.filterBlocks(m, pushed, false); err != nil {
			return nil, err
		}
		r.copyFilter = false
	}
	if pushed != nil && r.count != r.source.n {
		kept := r.source.measure(mask, r.selected)
		m.releaseQuery(r.retained - kept)
		r.retained = kept
	}
	db.explainActual.scan(ordinal, int64(scanned), int64(r.count))
	db.laneTools().readers++
	return r, nil
}

// A partially bound predicate may have allocated inputs and branch slots.
// Discard those before binding the outputs. Keep host prefetch on its
// ordinary buffered drive.
func (r *typedReader) bindFilter(f *rExpr, types []colType, mask []bool) bool {
	saved := r.typedExpressions
	var bound int64
	r.filter = r.predicate(f, types, mask, r.env, true, &bound)
	if r.filter != nil {
		r.filterInputs = uint8(len(r.inputs))
		return true
	}
	r.typedExpressions = saved
	return newHostBatch([]*rExpr{f}, r.env.exec.session.env.hosts) == nil
}

// A present predicate without a native program needs a separate ordered
// pass. Allocate its scratch only for the duration of that pass.
func (r *typedReader) needsOrderedFilter(f *rExpr) bool {
	return f != nil && r.filter == nil
}

func filterScratch(f *rExpr, width int) *typedRowScratch {
	touched := make([]bool, width)
	collectTouched(f, 0, touched)
	s := newTypedRowScratch(touched)
	return &s
}

// Bind consumer slots independently of who owns the incoming columns.
func bindTypedReader(p *selectPlan, env *evalEnv, types []colType) *typedReader {
	return bindStageReader(p, env, types, nil)
}

func bindStageReader(p *selectPlan, env *evalEnv, types []colType, demand projectionDemand) *typedReader {
	r := &typedReader{plan: p, env: env}
	r.nativeInputs = true
	// A match block is as immutable as a table or CTE block. The
	// producer has already gathered its slots in logical input order.
	r.borrowInputs = !p.hasWindow
	if f := p.postJoinFilter(); f != nil {
		mask := p.joinMask()
		if !r.bindFilter(f, types, mask) {
			return nil
		}
	}
	if p.isAgg {
		if !r.bindAggregates(types) {
			return nil
		}
	} else {
		if p.hasWindow {
			if !nativeOrderSlots(p.windowSpecs[0].order, types) {
				return nil
			}
			for _, j := range p.windowSpecs[0].partition {
				if types[j].DecSlot != 0 || needsHostKey(&types[j]) {
					return nil
				}
			}
			types = rowNumberTypes(types)
		}
		if !nativeOrderSlots(p.order, types) {
			return nil
		}
		if p.distinct {
			for _, e := range p.projections {
				if needsHostKey(&types[e.index]) {
					return nil
				}
			}
		}
		if !r.bindOutputs(types, demand) {
			return nil
		}
	}
	return r
}

// Preserve the separate WHERE pass. A speculative trap is replayed on
// just its block to find the first error and the exact accrued cost.
func (r *typedReader) selectRows(m *costMeter) error {
	if j := membershipInput(r.plan); j != nil {
		return r.selectMembership(j, m)
	}
	return r.filterBlocks(m, r.plan.postJoinFilter(), true)
}

// A pushed predicate follows the completed CTE scan, which already
// stepped every input. Only the separate WHERE pass adds a poll per row.
func (r *typedReader) filterBlocks(m *costMeter, predicate *rExpr, poll bool) error {
	// PollStep is a no-op without a cancellation channel. Avoid a separate
	// walk over every active position in that case.
	poll = poll && m.cancel != nil
	fresh := r.selected == nil
	if fresh {
		r.selected = make([][4]uint64, len(r.source.blocks))
	}
	ordered := r.needsOrderedFilter(predicate)
	var scratch *typedRowScratch
	if ordered {
		scratch = filterScratch(predicate, len(r.source.types))
	}
	for k := range r.source.blocks {
		b := &r.source.blocks[k]
		active := &r.selected[k]
		n := b.rows
		if fresh {
			selectionWords(active, nil, n, false)
		} else {
			n = selectedCount(active)
		}
		if ordered {
			r.env.exec.paths.add("fallback/filter", int64(n), 0, 0)
			r.env.exec.paths.add("filter/row", int64(n), int64(n), -1)
			if err := r.filterOrdered(k, predicate, scratch, m, poll); err != nil {
				return err
			}
			continue
		}
		if poll {
			for range n {
				if err := m.PollStep(); err != nil {
					return err
				}
			}
		}
		if r.filter == nil || n == 0 {
			continue
		}
		// Projection-only inputs can include a ROW_NUMBER column that
		// does not exist until after WHERE.
		r.loadInputs(b, r.inputs[:r.filterInputs])
		pb := predicateBatch{native: &r.batch, rows: b.rows}
		found := r.filter.eval(&pb, active, n)
		// Only an expression trap requires ordered evaluation.
		if pb.failed {
			r.env.exec.paths.add("fallback/filter", int64(n), 0, 0)
			r.env.exec.paths.add("filter/row", int64(n), int64(n), -1)
			r.env.exec.laneTools().typed.replayed++
			if scratch == nil {
				scratch = filterScratch(predicate, len(b.columns))
			}
			// The speculative pass already polled these positions.
			if err := r.filterOrdered(k, predicate, scratch, m, false); err != nil {
				return err
			}
			continue
		}
		r.env.exec.paths.add("filter/typed", int64(n), 0, -1)
		m.Charge(pb.charge + r.batch.extra)
		*active = found.yes
		r.count -= n - selectedCount(active)
		// HAVING can run inside a discardable aggregate attempt. Bound
		// speculative work to one block if the predicate reaches a limit.
		if err := m.Guard(); err != nil {
			return err
		}
	}
	return nil
}

// Never run a later row's conjunct before an earlier row has finished.
// Iterate set bits in source order, leaving unrelated columns untouched.
func (r *typedReader) filterOrdered(k int, f *rExpr, scratch *typedRowScratch, m *costMeter, poll bool) error {
	b := &r.source.blocks[k]
	active := &r.selected[k]
	paths := &r.env.exec.laneTools().typed
	for j, word := range active {
		for word != 0 {
			bit := bits.LeadingZeros64(word)
			mask := uint64(1) << (63 - bit)
			word &^= mask
			i := j*64 + bit
			if poll {
				if err := m.PollStep(); err != nil {
					return err
				}
			}
			paths.residualRows++
			keep, err := f.evalFilter(scratch.load(b, i), r.env, m)
			if err != nil {
				return err
			}
			if !keep {
				active[j] &^= mask
				r.count--
				// A later subquery can observe the released reservation.
				// HAVING accounts for complete group spools separately.
				if m.queryMemoryActive() && !r.copyFilter && f != r.plan.having {
					size := r.source.sizeAt(k*typedBatchRows+i, r.plan.relMasks[0])
					m.releaseQuery(size)
					r.retained -= size
				}
			}
		}
	}
	return m.Guard()
}

func (r *typedReader) evaluate(active *[4]uint64) bool {
	for j, x := range r.roots {
		if r.mixed != nil && r.mixed.charges != nil {
			r.batch.perRow = r.mixed.charges[j]
			if r.batch.perRow != nil {
				clear(r.batch.perRow[:])
			}
		}
		if x != nil && x.eval(&r.batch, active) == nil {
			return false
		}
	}
	return true
}

type typedProjection struct {
	*typedReader
	block, at int
	replay    bool
	charges   *[typedBatchRows]int64
	order     []int
	gather    typedBlock
}

// Slice the selection after filtering. Defer all projection, including
// possible traps, until a consumer requests the corresponding block.
func (r *typedReader) project() emitter {
	skip, end := r.plan.windowBounds(int64(r.count))
	take := end - skip
	if take != int64(r.count) {
		left := take
		for k := range r.selected {
			for j, word := range r.selected[k] {
				if left == 0 {
					r.selected[k][j] = 0
					continue
				}
				for skip > 0 && word != 0 {
					word &^= uint64(1) << (63 - bits.LeadingZeros64(word))
					skip--
				}
				for int64(bits.OnesCount64(word)) > left {
					word &= word - 1
				}
				left -= int64(bits.OnesCount64(word))
				r.selected[k][j] = word
			}
		}
	}
	return emitter{mode: emitTyped, typed: &typedProjection{typedReader: r}, end: take}
}

func (p *typedProjection) next(m *costMeter, dest *typedRelation) ([]Value, error) {
	for p.block < len(p.selected) {
		b := p.inputBlock()
		active := &p.selected[p.block]
		if p.at == 0 {
			p.loadBlock(b)
			if p.mixed == nil && p.branchBound > 0 {
				if p.charges == nil {
					p.charges = new([typedBatchRows]int64)
				} else {
					clear(p.charges[:])
				}
				p.batch.perRow = p.charges
			}
			p.replay = !p.evaluate(active)
			if p.replay {
				p.env.exec.laneTools().typed.replayed++
			}
		}
		for p.at < b.rows {
			i := p.at
			p.at++
			if active[i/64]&(uint64(1)<<(63-i%64)) == 0 {
				continue
			}
			if err := m.Step(); err != nil {
				return nil, err
			}
			m.Charge(costs.RowProduced)
			if !p.replay && p.mixed != nil {
				return p.emitMixed(b, i, m, dest)
			}
			if !p.replay {
				cost := p.cost
				if p.charges != nil {
					cost += p.charges[i]
				}
				// The cursor cannot rewind. Use the evaluator below if the
				// projection could trip a guard, including the entry check
				// on a bare column immediately after row_produced.
				// DISTINCT already evaluated its keys. Its output is an identity read.
				if p.plan.distinct || m.canBatchCosts() || !m.pendingTrips(cost) {
					m.Charge(cost)
					if dest != nil {
						return nil, p.retainOutput(dest, i, m)
					}
					out := make([]Value, len(p.roots))
					for j, x := range p.roots {
						out[j] = p.batch.columns[x.slot].value(i)
					}
					return out, nil
				}
			}
			row := b.row(i)
			out := make([]Value, len(p.roots))
			for j, e := range p.plan.projections {
				v, err := e.eval(row, p.env, m)
				if err != nil {
					return nil, err
				}
				out[j] = v
			}
			if dest != nil {
				if err := m.admitRow(out); err != nil {
					return nil, err
				}
				dest.appendRow(out)
			}
			return out, nil
		}
		p.block++
		p.at = 0
	}
	return nil, nil
}

func (r *typedReader) retainOutput(dest *typedRelation, i int, m *costMeter) error {
	r.appendOutput(dest, i)
	return dest.admitLast(m)
}

func (r *typedReader) appendOutput(dest *typedRelation, i int) {
	cols, at := dest.appendSlot()
	for j, x := range r.roots {
		cols[j].transfer(at, &r.batch.columns[x.slot], i, &dest.text)
	}
}

// Owned rows only grow the account, so the last row sets the peak.
// Repeated projections owe separate payload charges even for shared slots.
func (r *typedReader) reserveOutput(dest *typedRelation, active *[4]uint64, kept int, q queryAccount) bool {
	size := int64(kept) * dest.rowBytes()
	for _, x := range r.roots {
		c := &r.batch.columns[x.slot]
		if c.class != layoutVarbytes && c.class != layoutDecimal {
			continue
		}
		size += c.selectedPayload(r.batch.rows, active)
	}
	return q.tryReserve(size)
}

func (r *typedReader) appendSelection(dest *typedRelation, active *[4]uint64) {
	for j, w := range active {
		for live := bits.Reverse64(w); live != 0; live &= live - 1 {
			r.appendOutput(dest, j*64+bits.TrailingZeros64(live))
		}
	}
}

func (p *typedProjection) release(m *costMeter) {
	if p != nil && p.retained != 0 {
		m.releaseQuery(p.retained)
		p.retained = 0
	}
}

// Transfer the private selection after applying the projection's window.
// Immutable columns can be aliased in any order. Each alias still owes
// its own logical slot and selected payload while the input is retained.
func (p *typedProjection) forward(dest *typedRelation, reader *typedReader, m *costMeter, n int64) (bool, error) {
	if p.order != nil || p.mixed != nil || p.selected == nil || p.plan.isAgg ||
		p.plan.hasWindow || p.plan.distinct || !projectsOnlyColumns(p.plan) ||
		len(p.plan.rels) != 1 || !p.plan.rels[0].sealedInput(&p.env.ctes) {
		return false, nil
	}
	identity := len(p.plan.projections) == len(p.source.types)
	size := n * dest.rowBytes()
	mask := reader.plan.relMasks[0]
	var untouched int64
	for j, e := range p.plan.projections {
		t, out := &p.source.types[e.index], &dest.types[j]
		if t.Scalar != out.Scalar || t.Host != out.Host || t.DecSlot != out.DecSlot || t.DecScale != out.DecScale {
			return false, nil
		}
		if t.Scalar.isClass(layoutVarbytes) || t.Scalar.IsDecimal() {
			payload := p.columnPayload(e.index)
			size += payload
			if j < len(mask) && !mask[j] {
				untouched += payload
			}
		}
		identity = identity && j == e.index
	}
	// Allocate headers only for visible blocks. With very few rows per
	// block, dense packing uses less space than a header for each alias.
	blocks := 0
	for _, active := range p.selected {
		if active != [4]uint64{} {
			blocks++
		}
	}
	if !identity && n < int64(blocks)*16 {
		return false, nil
	}
	if m.pendingTrips(n*costs.RowProduced) || !m.query.tryReserve(size) {
		return false, nil
	}
	// As for a dense projection, admit every output first. Only the
	// reader's touched payloads transfer into its input and WHERE spools.
	m.releaseQuery(untouched)
	reader.count, reader.retained = int(n), size-untouched
	if identity && blocks == len(p.source.blocks) && m.cancel == nil {
		reader.selected = p.selected
		dest.blocks, dest.n = p.source.blocks, p.source.n
		m.Charge(n * costs.RowProduced)
		return true, nil
	}
	reader.selected = p.selected[:0]
	dest.blocks = make([]typedBlock, 0, blocks)
	var cols []batchColumn
	if !identity {
		cols = make([]batchColumn, blocks*len(dest.types))
	}
	for k, b := range p.source.blocks {
		if p.selected[k] == [4]uint64{} {
			continue
		}
		if m.cancel != nil {
			kept := selectedCount(&p.selected[k])
			if err := m.pollBatch(kept); err != nil {
				m.releaseQuery(reader.retained)
				return true, err
			}
			m.Charge(int64(kept) * costs.RowProduced)
		}
		if !identity {
			out := cols[:len(dest.types):len(dest.types)]
			cols = cols[len(dest.types):]
			for j, e := range p.plan.projections {
				out[j] = b.columns[e.index]
			}
			b.columns = out
		}
		reader.selected = append(reader.selected, p.selected[k])
		dest.blocks = append(dest.blocks, b)
		dest.n += b.rows
	}
	if m.cancel == nil {
		m.Charge(n * costs.RowProduced)
	}
	return true, nil
}

func (p *typedProjection) drain(dest *typedRelation, m *costMeter, n int64, reader *typedReader) error {
	defer p.release(m)
	if reader != nil {
		if ok, err := p.forward(dest, reader, m, n); ok {
			return err
		}
	}
	// A complete direct projection can share the source blocks. If any
	// row could hit a guard or fail admission, let next find that row.
	if p.order == nil && n == int64(p.source.n) && p.mixed == nil && projectsOnlyColumns(p.plan) &&
		m.cancel == nil && !m.pendingTrips(n*costs.RowProduced) {
		var size int64
		if m.queryMemoryActive() {
			size = n * dest.rowBytes()
			for _, e := range p.plan.projections {
				size += p.columnPayload(e.index)
			}
		}
		if m.query.tryReserve(size) {
			columns := make([]int, len(p.plan.projections))
			for j, e := range p.plan.projections {
				columns[j] = e.index
			}
			dest.appendDense(p.source, columns)
			m.Charge(n * costs.RowProduced)
			return nil
		}
	}
	// The collector wants the entire selected window. Keep the source
	// reservation until the last output, and leave the first uncertain
	// block untouched for next to settle in projection order.
	if p.mixed == nil && !p.plan.distinct && m.cancel == nil {
		for ; p.block < len(p.selected) && n > 0; p.block++ {
			active := &p.selected[p.block]
			kept := selectedCount(active)
			if kept == 0 {
				continue
			}
			p.loadBlock(p.inputBlock())
			if !p.evaluate(active) {
				break
			}
			cost := int64(kept)*costs.RowProduced + p.expressionCost(kept)
			if m.pendingTrips(cost) || m.queryMemoryActive() && !p.reserveOutput(dest, active, kept, m.query) {
				break
			}
			m.Charge(cost)
			p.appendSelection(dest, active)
			n -= int64(kept)
		}
	}
	for range n {
		if _, err := p.next(m, dest); err != nil {
			return err
		}
	}
	return nil
}

// The caller owns the group table. Bind the same operands for each reduction.
func (r *typedReader) bindAggregates(types []colType) bool {
	p := r.plan
	if directCountDistinct(p) {
		r.countKey = p.aggSpecs[0].operand
		_, ok := typedLayout(&types[r.countKey.index])
		return ok
	}
	if len(p.groupSets) != 1 || len(p.aggSpecs) > maxTypedSlots {
		return false
	}
	r.operands = make([]colType, len(p.aggSpecs))
	var window bool
	for j := range p.aggSpecs {
		spec := &p.aggSpecs[j]
		if spec.distinct {
			if len(p.groupKeys) == 0 || spec.plan != planCount || spec.order != nil || !discardSafe(spec.filter) ||
				spec.operand == nil || spec.operand.kind != reColumn || spec.operand.collation != nil ||
				!leafIntegerLayout(&types[spec.operand.index]) {
				return false
			}
			r.distinctCounts++
		} else if !vectorizedSpecEligible(spec) {
			return false
		}
		window = window || spec.filter != nil || callsHost(spec.operand)
	}
	if r.distinctCounts != 0 && !r.env.exec.boundedBlockingEligible(p) {
		return false
	}
	if window {
		// A membership table can decline before the group fold. Its
		// ordered callback handover would also need the private sets.
		return r.bindConsumer(types) && (r.distinctCounts == 0 || !r.hasCallbacks())
	}
	for j, spec := range p.aggSpecs {
		r.cost += costs.AggregateAccumulate
		if spec.plan == planCountStar {
			r.roots = append(r.roots, nil)
			continue
		}
		if spec.operand.kind == reColumn {
			r.operands[j] = types[spec.operand.index]
		} else {
			var ok bool
			if r.operands[j], ok = spec.expressionType(); !ok {
				return false
			}
		}
		x := r.bindProjection(spec.operand, types, r.env)
		if x == nil {
			return false
		}
		if decimalExpression(spec.operand) {
			r.operands[j].DecSlot, r.operands[j].DecScale = 16, r.batch.columns[x.slot].decScale
		}
		if !batchReduction(&spec, &r.operands[j]) {
			return false
		}
		r.bindExtremum(j, x)
		// Integer literals use a wide slot. The wide SUM kernel is decimal.
		if spec.plan == planSumInt && r.batch.columns[x.slot].class == layoutInt64 {
			return false
		}
		r.roots = append(r.roots, x)
		r.cost += x.cost
	}
	return true
}

// Register the final slot, after any FILTER has applied its private
// validity bitmap. Both ordinary and callback lists share the probe.
func (r *typedReader) bindExtremum(j int, x *typedExpr) {
	plan := r.plan.aggSpecs[j].plan
	if (plan == planMin || plan == planMax) && (r.batch.columns[x.slot].class == layoutVarbytes || fixedDecimalColumn(&r.operands[j])) {
		if r.extrema == nil {
			r.extrema = &pendingReductions{source: &r.typedExpressions}
		}
		r.extrema.add(j, x.slot, plan)
	}
}

// The empty group's fixed charge is already held. Variable states may
// shrink again before the end of a block, so use the grouped prefix
// calculation with all selected rows mapped to ordinal zero.
func (r *typedReader) foldResident(accs []*acc, groups, seen *stateMap, m *costMeter) (bool, error) {
	if r.countKey != nil {
		err := r.foldDistinct(accs[0], seen, m)
		if err == errDistinctSpill {
			return false, nil
		}
		return true, err
	}
	if !m.queryMemoryActive() || r.count == 0 {
		return r.tryFold(accs, m)
	}
	variable := r.extrema != nil
	for _, s := range r.plan.aggSpecs {
		variable = variable || s.plan == planSumDecimal || s.plan == planAvg
	}
	if !variable {
		return r.tryFold(accs, m)
	}
	if r.hasCallbacks() {
		// The state holder can admit every prefix. An ordered handover
		// now needs only this window's answers, even on an operand trap.
		free := min(int64(groups.budget)-groups.bytes, m.query.limit-m.mark().queryUsed)
		if saturatingCostAdd(r.callbackGrowth(), r.extremumPayload()) > free {
			return false, nil
		}
		if err := r.fold(accs, m); err != nil {
			return false, err
		}
		var size int64
		for _, a := range accs {
			size += accVariableBytes(a)
		}
		if err := groups.charge.reserve(m, size); err != nil {
			return false, err
		}
		groups.bytes += size
		return true, nil
	}
	g := newBatchGroups(r.plan, r.env, m, true)
	if int64(r.count) > math.MaxUint32 || !g.bind(r, r.source.types) {
		return false, nil
	}
	defer g.fold.releaseDense()
	d, t := g.fold.dense, r.extrema
	mark := m.mark()
	free := min(int64(groups.budget)-groups.bytes, m.query.limit-mark.queryUsed)
	var size, peak int64
	for k := range r.source.blocks {
		active := &r.selected[k]
		n := selectedCount(active)
		if n == 0 {
			continue
		}
		r.loadBlock(&r.source.blocks[k])
		if !r.evaluateBlock(active, m) {
			m.rewind(mark)
			return false, nil
		}
		d.selected = *active
		t.probeWindow(*active, d, n, 0, math.MaxInt64)
		peak = max(peak, size+t.rowPeak)
		if peak > free {
			m.rewind(mark)
			return false, nil
		}
		size += t.delta
		d.n = 1
		if err := g.accumulate(r, n); err != nil {
			return false, r.replayFold(m, mark, err)
		}
	}
	if err := g.fold.mergeDense(0, &laneGroup{}, accs, m); err != nil {
		return false, r.replayFold(m, mark, err)
	}
	if !groups.charge.tryReserveDirect(peak) {
		m.rewind(mark)
		return false, nil
	}
	groups.charge.release(peak - size)
	groups.bytes += size
	r.env.exec.paths.add("aggregate/typed", int64(r.count), 0, -1)
	return true, nil
}

// The caller owns fresh accumulators and can discard them on a decline.
// Only the fold is speculative. The CTE scan and WHERE have already run.
func (r *typedReader) tryFold(accs []*acc, m *costMeter) (bool, error) {
	// DISTINCT consumes the selection in place and handles its own guards.
	if r.countKey != nil {
		return true, r.foldDistinct(accs[0], nil, m)
	}
	if m.canBatchCosts() || r.hasCallbacks() {
		return true, r.fold(accs, m)
	}
	mark := m.mark()
	if err := r.fold(accs, m); err != nil {
		return false, r.replayFold(m, mark, err)
	}
	return true, nil
}

func (r *typedReader) replayFold(m *costMeter, mark meterMark, err error) error {
	if m.canBatchCosts() {
		return err
	}
	if executionStopped(err) {
		return err
	}
	m.rewind(mark)
	r.env.exec.laneTools().typed.replayed++
	return nil
}

func (r *typedReader) fold(accs []*acc, m *costMeter) error {
	reuse := sharedAggregates(r.plan.aggSpecs, r.roots, m, false)
	for k := range r.source.blocks {
		b := &r.source.blocks[k]
		active := &r.selected[k]
		n := selectedCount(active)
		if n == 0 {
			continue
		}
		r.loadBlock(b)
		// Even the most negative int32 cannot overflow an int64 sum in
		// this many rows. Beyond that bound check every prefix in order.
		if int64(r.count) > math.MaxUint32 || !r.evaluateBlock(active, m) {
			r.env.exec.paths.add("fallback/aggregate", int64(n), 0, 0)
			r.env.exec.paths.add("aggregate/row", int64(n), int64(n), -1)
			env := *r.env
			if r.hasCallbacks() {
				env.hostBatch = r.consumer.host
				env.hostBatch.detachResults()
			}
			for i := range b.rows {
				if active[i/64]&(uint64(1)<<(63-i%64)) == 0 {
					continue
				}
				if err := m.Step(); err != nil {
					return err
				}
				row := b.row(i)
				if env.hostBatch != nil {
					env.hostBatch.row = i
				}
				if err := foldPipelineRow(r.plan, accs, row, &env, m); err != nil {
					return err
				}
			}
			continue
		}
		if r.extrema != nil {
			r.extrema.prepare(*active, accs, nil)
		}
		r.env.exec.paths.add("aggregate/typed", int64(n), 0, -1)
		if err := r.reduceBatch(accs, active, n, m, reuse); err != nil {
			return err
		}
		if err := m.Guard(); err != nil {
			return err
		}
	}
	return nil
}

func (r *typedReader) expressionCost(n int) int64 {
	return int64(n)*r.cost + r.batch.extra
}

// All expressions and pending reductions have succeeded before the first accumulator changes.
func (r *typedReader) reduceBatch(accs []*acc, active *[4]uint64, n int, m *costMeter, reuse aggregateReuse) error {
	if err := m.pollBatch(n); err != nil {
		return err
	}
	m.Charge(r.expressionCost(n))
	if r.extrema != nil {
		r.extrema.commit(accs, nil, m)
	}
	var mask [32]byte
	for j, w := range active {
		binary.BigEndian.PutUint64(mask[j*8:], w)
	}
	for j, x := range r.roots {
		if reuse.skipFold(j) {
			continue
		}
		a := accs[j]
		if x == nil {
			a.count += int64(n)
			continue
		}
		col := &r.batch.columns[x.slot]
		if r.extrema != nil && r.extrema.handles(j) {
			continue // already folded in scan order
		}
		if a.plan == planSumDecimal || a.plan == planAvg {
			if err := a.addSlots(col, active, decimalWorkCost(reuse.extra(j)), m); err != nil {
				return err
			}
			continue
		}
		c := multiColumn{accs: accs[j : j+1], ty: &r.operands[j], sum: a.plan == planSumInt || a.floatSum != nil, extrema: a.plan == planMin || a.plan == planMax}
		if err := c.foldBatch(col, r.batch.rows, &mask, m); err != nil {
			return err
		}
	}
	reuse.restore(accs)
	return nil
}

// ARRAY constructors, row-valued membership and conversions need flat
// values. For one scalar column, read its slots without rebuilding rows.
func (r relationBuffer) values(rowValued bool) []Value {
	out := make([]Value, r.count())
	if r.native != nil && !rowValued {
		for k := range r.native.blocks {
			b := &r.native.blocks[k]
			for i := range b.rows {
				out[k*typedBatchRows+i] = b.columns[0].value(i)
			}
		}
	} else {
		for i := range out {
			out[i] = subqueryRowValue(r.row(i), rowValued)
		}
	}
	return out
}

// The original spool owns its full charge during WHERE. Keep the selected
// positions only when the second spool fits alongside it. On a decline
// the original bitmap and meter must still describe the entire input.
func (r *typedReader) filterSpool(dst *rowSpool, m *costMeter) error {
	f := r.plan.postJoinFilter()
	if !discardSafe(f) || observesGroupAccount(f) {
		return nil
	}
	mark := m.mark()
	count, size, selected := r.count, r.retained, r.selected
	if f != nil && selected != nil {
		// The ordered spill path needs the projection's original mask.
		r.selected = slices.Clone(selected)
	}
	r.copyFilter = true
	err := r.selectRows(m)
	r.copyFilter = false
	if err == nil {
		if r.count != count {
			r.retained = r.source.measure(nil, r.selected)
		}
		if dst.keepTyped(r) {
			return nil
		}
	} else if executionStopped(err) {
		return err
	}
	r.count, r.retained, r.selected = count, size, selected
	m.rewind(mark)
	return nil
}

// A typed spool is sealed at admission. The entire logical spool must
// fit. If either bound declines, push individual rows through normal spill.
func (s *rowSpool) keepTyped(r *typedReader) bool {
	bytes := r.retained
	if bytes > int64(s.budget) || !s.charge.tryReserveDirect(bytes) {
		return false
	}
	s.native = r
	s.count = int64(r.count)
	s.bytes = int(bytes)
	return true
}

func (r *typedReader) each(fn func(storedRow) error) error {
	if r.source.prefix != nil {
		for i := range r.source.n {
			row := make(storedRow, len(r.source.types))
			r.source.readInto(i, row)
			if err := fn(row); err != nil {
				return err
			}
		}
		return nil
	}
	for k := range r.source.blocks {
		b := &r.source.blocks[k]
		for i := range b.rows {
			if r.selected != nil && r.selected[k][i/64]&(uint64(1)<<(63-i%64)) == 0 {
				continue
			}
			if err := fn(b.row(i)); err != nil {
				return err
			}
		}
	}
	return nil
}

// A whole-group batch skips the row map's per-fold admission. Bound
// every prefix using the entire selected payload for each text extremum
// and ten base-10000 digits for a signed 64-bit input times a row count.
func (r *typedReader) wholeFits(groups *stateMap) bool {
	if !groups.measuring() {
		return true
	}
	free := int64(groups.budget) - groups.bytes
	for j, spec := range r.plan.aggSpecs {
		// A replayed arithmetic expression may produce more than 39
		// digits. Include those possible prefixes in spill admission.
		if spec.operand != nil && decimalExpression(spec.operand) && spec.plan != planCount {
			digits := r.decimalBound(r.roots[j])
			if spec.plan == planSumDecimal || spec.plan == planAvg {
				digits += 19
			}
			free -= decGroups(digits) * memoryDecimalGroup
		} else {
			switch spec.plan {
			case planSumDecimal, planAvg:
				free -= decimalPrefixBytes(&r.operands[j])
			case planMin, planMax:
				if t := &r.operands[j]; fixedDecimalColumn(t) {
					free -= decGroups(39+uint32(max(-t.DecScale, 0))) * memoryDecimalGroup
				} else if r.batch.columns[r.roots[j].slot].class == layoutVarbytes {
					// Computed text can exceed all input payloads, even
					// on replay. Only stored spans have this upper bound.
					if r.roots[j].text != nil {
						return false
					}
					free -= r.retained - int64(r.count)*r.source.rowBytes()
				}
			}
		}
		if free < 0 {
			return false
		}
	}
	return true
}
