package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// A relationBuffer owns one materialized result. Numeric columns are dense
// in result order, independent of scratch or page lifetimes. A CTE may have
// many readers, so neither its columns nor its row slice is filtered in place.
type relationBuffer struct {
	rows   []storedRow
	native *typedRelation
}

type typedRelation struct {
	types  []colType
	blocks []typedBatch
	n      int
}

// Only a pipeline can borrow variable-width slots. Owned results use
// the fixed-width row charge below.
func batchSchema(types []resolvedType, borrowText bool) []colType {
	if len(types) == 0 || len(types) > maxTypedSlots {
		return nil
	}
	out := make([]colType, len(types))
	for i, t := range types {
		st, ok := resolvedToScalar(t)
		if !ok || t.kind == rtHost {
			return nil
		}
		out[i].Scalar = st
		if !st.IsInteger() && !st.IsFloat() && !(borrowText && leafTextKey(&out[i])) {
			return nil
		}
	}
	return out
}

func (r *typedRelation) rowBytes() int64 {
	return memoryRow + int64(len(r.types))*memoryValue
}

func (r *typedRelation) appendSlot() ([]batchColumn, int) {
	i := r.n % typedBatchRows
	if i == 0 {
		b, _ := newTypedBatch(r.types)
		r.blocks = append(r.blocks, b)
	}
	b := &r.blocks[r.n/typedBatchRows]
	r.n++
	b.rows++
	return b.columns, i
}

func (r *typedRelation) appendRow(row []Value) {
	cols, i := r.appendSlot()
	for j, v := range row {
		cols[j].put(i, v)
	}
}

// An integer constant may occupy a wider scratch slot than the SQL result.
func (dst *batchColumn) copySlot(at int, src *batchColumn, i int) {
	if dst.class == layoutVarbytes {
		dst.text[at] = src.text[i]
	}
	if src.nulls[i/8]&(0x80>>(i%8)) != 0 {
		dst.nulls[at/8] |= 0x80 >> (at % 8)
		return
	}
	switch dst.class {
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

func (b *typedBatch) row(i int) storedRow {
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
		return int64(r.native.n) * r.native.rowBytes()
	}
	return measureRows(acct, r.rows)
}

// A reference owes the entire CTE scan before admission of its own
// relation buffer. Numeric slots have constant size even under a mask.
func (r relationBuffer) readCTE(m *costMeter, mask []bool) error {
	for range r.count() {
		if err := m.Step(); err != nil {
			return err
		}
		m.Charge(costs.CteScanRow)
	}
	if m.queryMemoryActive() {
		for i := range r.count() {
			if r.native != nil {
				if err := m.reserveQuery(r.native.rowBytes()); err != nil {
					return err
				}
			} else if err := m.admitRowMasked(r.rows[i], mask); err != nil {
				return err
			}
		}
	}
	return nil
}

// Keep ordinary results at operators that already own a different buffer
// (sort, set operations, grouping). ANALYZE needs the original frames.
func (db *engine) relationSchema(q *queryPlan) []colType {
	p := q.sel
	if db.explainActual != nil || db.laneTools().relationsOff || p == nil || p.isAgg || p.hasWindow || p.distinct || p.distinctOn != 0 || len(p.rels) != 1 || p.rels[0].srf != nil || len(p.order) > 0 && !p.phys.pkOrdered {
		return nil
	}
	// A whole-key lookup or a one-row window cannot amortize a block.
	if p.limit != nil && *p.limit <= 1 {
		return nil
	}
	if b := p.phys.relBounds[0]; b != nil && b.pk != nil && len(b.pk.eqCols) == b.pk.memberCount && len(b.pk.rangeTerms) == 0 {
		return nil
	}
	return batchSchema(p.columnTypes, false)
}

func (db *engine) execRelation(q *queryPlan, outer []storedRow, params []Value, ctes cteCtx) (relationBuffer, int64, error) {
	types := db.relationSchema(q)
	if types == nil {
		r, err := db.execQueryPlan(q, outer, params, ctes)
		return relationBuffer{rows: rowsFromValues(r.rows)}, r.cost, err
	}
	p := q.sel
	dest := &typedRelation{types: types}
	rng, m := db.session.statementRng(), db.session.newMeter()
	em, err := db.execSelectEmit(p, outer, params, ctes, rng, m, dest)
	if err != nil {
		return relationBuffer{}, 0, err
	}
	switch em.mode {
	case emitTyped:
		err = em.typed.drain(dest, m, em.end)
	case emitColumnar:
		// Keep the gather's reservation until all output rows are admitted.
		for i := em.start; i < em.end; i++ {
			if err = m.Step(); err != nil {
				break
			}
			m.Charge(costs.RowProduced)
			if err = m.Guard(); err != nil {
				break
			}
			if err = m.reserveQuery(dest.rowBytes()); err != nil {
				break
			}
			cols, at := dest.appendSlot()
			for j, c := range em.projCols {
				cols[j].put(at, em.cols[c][i])
			}
		}
		em.colCharge.releaseAll()
	default:
		// Streaming scans have already filled dest. A producer without a
		// native drive can still feed a typed parent through this bridge.
		var rows [][]Value
		rows, err = em.drainEager(db, p, outer, params, ctes, rng, m)
		for _, row := range rows {
			dest.appendRow(row)
		}
	}
	if err != nil {
		return relationBuffer{}, 0, err
	}
	db.laneTools().relations++
	return relationBuffer{native: dest}, m.Accrued, nil
}

// typedReader owns a separate bitmap per block. Expressions borrow
// immutable source slices for one block at a time.
type typedReader struct {
	source   *typedRelation
	selected [][4]uint64
	count    int
	typedExpressions
	filter   *leafPredicate
	roots    []*typedExpr
	operands []colType
	extrema  *textReductions
	cost     int64
	plan     *selectPlan
	env      *evalEnv
}

func (r *typedReader) loadBlock(b *typedBatch) {
	r.batch.rows = b.rows
	for _, in := range r.inputs {
		r.batch.columns[in.expr.slot] = b.columns[in.column]
	}
}

// Only single-input consumers with no intervening reorder can read the
// incoming ordinal directly. Pushed predicates in the body already ran.
func (db *engine) readTyped(p *selectPlan, env *evalEnv, m *costMeter) (*typedReader, error) {
	if len(p.groupKeys) != 0 || db.explainActual != nil || db.laneTools().relationsOff || !m.canBatchCosts() || len(p.rels) != 1 || p.rels[0].lateral || p.hasWindow || p.distinct || p.distinctOn != 0 || len(p.order) != 0 || p.whereContradiction() {
		return nil, nil
	}
	rel := p.rels[0]
	body, outer := rel.derived, env.outer
	var buf relationBuffer
	if rel.cte != nil {
		i := *rel.cte
		switch env.ctes.modes[i] {
		case cteMaterialize:
			buf = env.ctes.buffers[i]
			if buf.native == nil {
				return nil, nil
			}
		case cteInline:
			if body == nil {
				body = &env.ctes.bindings[i].plan
			}
			outer = env.ctes.outers[i]
		default:
			return nil, nil
		}
	}
	var types []colType
	if buf.native != nil {
		types = buf.native.types
	} else if body != nil {
		types = db.relationSchema(body)
	}
	if types == nil {
		return nil, nil
	}
	if _, pushed := p.pushedFilter(0); pushed != nil {
		return nil, nil
	}
	r := bindTypedReader(p, env, types)
	if r == nil {
		return nil, nil
	}
	if buf.native != nil {
		if err := buf.readCTE(m, p.relMasks[0]); err != nil {
			return nil, err
		}
	} else {
		result, cost, err := db.execRelation(body, outer, env.params, env.ctes)
		if err != nil {
			return nil, err
		}
		m.Charge(cost)
		buf = result
	}
	r.source = buf.native
	r.count = r.source.n
	db.laneTools().readers++
	return r, nil
}

// Bind consumer slots independently of who owns the incoming columns.
func bindTypedReader(p *selectPlan, env *evalEnv, types []colType) *typedReader {
	r := &typedReader{plan: p, env: env}
	r.nativeInputs = true
	if f := p.postJoinFilter(); f != nil {
		var bound int64
		r.filter = r.predicate(f, types, p.relMasks[0], env, true, &bound)
		if r.filter == nil {
			return nil
		}
	}
	if p.isAgg {
		if !r.bindAggregates(types) {
			return nil
		}
	} else {
		if len(p.projections) > maxTypedSlots {
			return nil
		}
		for _, e := range p.projections {
			x := r.bindProjection(e, types, env)
			if x == nil {
				return nil
			}
			r.roots = append(r.roots, x)
			r.cost += x.cost
		}
	}
	return r
}

// Preserve the separate WHERE pass. A speculative trap is replayed on
// just its block to find the first error and the exact accrued cost.
func (r *typedReader) selectRows(m *costMeter) error {
	r.selected = make([][4]uint64, len(r.source.blocks))
	for k := range r.source.blocks {
		b := &r.source.blocks[k]
		active := &r.selected[k]
		selectionWords(active, nil, b.rows, false)
		for range b.rows {
			if err := m.PollStep(); err != nil {
				return err
			}
		}
		if r.filter == nil {
			continue
		}
		r.loadBlock(b)
		pb := predicateBatch{native: &r.batch, rows: b.rows}
		found := r.filter.eval(&pb, active, b.rows)
		if pb.failed {
			*active = [4]uint64{}
			for i := range b.rows {
				keep, err := r.plan.postJoinFilter().evalFilter(b.row(i), r.env, m)
				if err != nil {
					return err
				}
				if keep {
					active[i/64] |= uint64(1) << (63 - i%64)
				}
			}
		} else {
			m.Charge(pb.charge)
			*active = found.yes
		}
		r.count -= b.rows - selectedCount(active)
	}
	return nil
}

func (r *typedReader) evaluate(active *[4]uint64) bool {
	for _, x := range r.roots {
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
}

// Slice the selection after filtering. Defer all projection, including
// possible traps, until a consumer requests the corresponding block.
func (r *typedReader) project() emitter {
	skip, take := int64(0), int64(r.count)
	if r.plan.offset != nil {
		skip = min(*r.plan.offset, take)
		take -= skip
	}
	if r.plan.limit != nil {
		take = min(take, *r.plan.limit)
	}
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
	for p.block < len(p.source.blocks) {
		b := &p.source.blocks[p.block]
		active := &p.selected[p.block]
		if p.at == 0 {
			p.loadBlock(b)
			p.replay = !p.evaluate(active)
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
			if !p.replay {
				m.Charge(p.cost)
				if dest != nil {
					if err := m.reserveQuery(dest.rowBytes()); err != nil {
						return nil, err
					}
					cols, at := dest.appendSlot()
					for j, x := range p.roots {
						cols[j].copySlot(at, &p.batch.columns[x.slot], i)
					}
					return nil, nil
				}
				out := make([]Value, len(p.roots))
				for j, x := range p.roots {
					out[j] = p.batch.columns[x.slot].value(i)
				}
				return out, nil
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

func (p *typedProjection) drain(dest *typedRelation, m *costMeter, n int64) error {
	for range n {
		if _, err := p.next(m, dest); err != nil {
			return err
		}
	}
	m.releaseQuery(int64(p.count) * p.source.rowBytes())
	return nil
}

// The caller owns the group table. Bind the same operands for each reduction.
func (r *typedReader) bindAggregates(types []colType) bool {
	p := r.plan
	if len(p.groupSets) != 1 || len(p.aggSpecs) > maxTypedSlots {
		return false
	}
	r.operands = make([]colType, len(p.aggSpecs))
	for j, spec := range p.aggSpecs {
		if spec.distinct || spec.order != nil || spec.filter != nil {
			return false
		}
		r.cost += costs.AggregateAccumulate
		switch spec.plan {
		case planCountStar:
			r.roots = append(r.roots, nil)
			continue
		case planCount, planSumInt, planSumDecimal, planAvg, planSumFloat32, planSumFloat64, planAvgFloat32, planAvgFloat64, planMin, planMax:
		default:
			return false
		}
		if spec.operand == nil {
			return false
		}
		if spec.operand.kind == reColumn {
			r.operands[j] = types[spec.operand.index]
		} else if spec.operandScalar != nil {
			r.operands[j].Scalar = *spec.operandScalar
		} else {
			return false
		}
		var x *typedExpr
		if spec.plan == planCount || textAggregate(&spec, &r.operands[j]) {
			x = r.bindProjection(spec.operand, types, r.env)
		} else {
			x = r.bind(spec.operand, types, r.env)
		}
		if x == nil {
			return false
		}
		if spec.plan != planCount && r.batch.columns[x.slot].class == layoutVarbytes {
			if r.extrema == nil {
				r.extrema = &textReductions{source: &r.typedExpressions}
			}
			r.extrema.add(j, x.slot, spec.plan)
		}
		// Integer literals use a wide slot. The wide SUM kernel is decimal.
		if spec.plan == planSumInt && r.batch.columns[x.slot].class == layoutInt64 {
			return false
		}
		r.roots = append(r.roots, x)
		r.cost += x.cost
	}
	return true
}

func (r *typedReader) fold(accs []*acc, m *costMeter) error {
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
		if int64(r.count) > math.MaxUint32 || !r.evaluate(active) {
			for i := range b.rows {
				if active[i/64]&(uint64(1)<<(63-i%64)) == 0 {
					continue
				}
				if err := m.Step(); err != nil {
					return err
				}
				row := b.row(i)
				if err := foldPipelineRow(r.plan, accs, row, r.env, m); err != nil {
					return err
				}
			}
			continue
		}
		if err := r.reduceBatch(accs, active, n, m); err != nil {
			return err
		}
	}
	return nil
}

// All operator expressions have succeeded before the first accumulator changes.
func (r *typedReader) reduceBatch(accs []*acc, active *[4]uint64, n int, m *costMeter) error {
	for range n {
		if err := m.PollStep(); err != nil {
			return err
		}
	}
	m.Charge(int64(n) * r.cost)
	if r.extrema != nil {
		r.extrema.prepare(*active, accs, nil, nil)
		r.extrema.commit(accs, nil, m)
	}
	var mask [32]byte
	for j, w := range active {
		binary.BigEndian.PutUint64(mask[j*8:], w)
	}
	for j, x := range r.roots {
		a := accs[j]
		if x == nil {
			a.count += int64(n)
			continue
		}
		col := &r.batch.columns[x.slot]
		if col.class == layoutVarbytes && a.plan != planCount {
			continue // already folded in scan order
		}
		if a.plan == planSumDecimal || a.plan == planAvg {
			for k, w := range active {
				for w != 0 {
					i := bits.LeadingZeros64(w)
					w &^= uint64(1) << (63 - i)
					if err := a.fold(col.value(64*k+i), m); err != nil {
						return err
					}
				}
			}
			continue
		}
		c := multiColumn{accs: accs[j : j+1], ty: &r.operands[j], sum: a.plan == planSumInt || a.floatSum != nil, extrema: a.plan == planMin || a.plan == planMax}
		if err := c.foldBatch(col, r.batch.rows, &mask, m); err != nil {
			return err
		}
	}
	return nil
}

// IN, ANY and ARRAY retain a flat value vector. A one-column numeric
// result can populate that vector directly without an intermediate row.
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

// A typed spool is sealed at admission. The entire logical spool must
// fit. If either bound declines, push individual rows through normal spill.
func (s *rowSpool) keepTyped(r *typedReader) bool {
	bytes := int64(r.count) * r.source.rowBytes()
	if bytes > int64(s.budget) || !s.charge.tryReserveDirect(bytes) {
		return false
	}
	s.native = r
	s.count = int64(r.count)
	s.bytes = int(bytes)
	return true
}

func (r *typedReader) each(fn func(storedRow) error) error {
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
