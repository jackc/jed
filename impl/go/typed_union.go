package jed

// Check the whole tree before either arm can run. The ordinary combine
// owns conversions, matching and collated sort decorations.
func (db *engine) unionSchema(s *setOpPlan, ctes *cteCtx) []colType {
	if s.op != setOpUnion || !s.all ||
		s.lhsConvert != nil || s.rhsConvert != nil {
		return nil
	}
	for _, key := range s.order {
		if key.collation != nil {
			return nil
		}
	}
	left := db.relationSchema(&s.lhs, ctes)
	if left == nil || !nativeOrderSlots(s.order, left) {
		return nil
	}
	right := db.relationSchema(&s.rhs, ctes)
	if right == nil {
		return nil
	}
	a, b := s.lhs.columnTypes(), s.rhs.columnTypes()
	for j, t := range left {
		// Integer unification only widens the physical slot. No SQL
		// value conversion, payload growth or deferred error is possible.
		if s.columnTypes[j].kind == rtInt && a[j].kind == rtInt && b[j].kind == rtInt {
			left[j].Scalar = s.columnTypes[j].intTy
			continue
		}
		if !resolvedTypeEqual(a[j], s.columnTypes[j]) || !resolvedTypeEqual(b[j], s.columnTypes[j]) ||
			t.DecSlot != right[j].DecSlot || t.DecScale != right[j].DecScale {
			return nil
		}
	}
	return left
}

// Flatten only the transfer of admitted rows. Each leaf still finishes
// on its own meter, in the order execSetOpPlan would run it.
func (db *engine) appendQuery(q *queryPlan, dest *typedRelation, outer []storedRow, params []Value, ctes cteCtx, reader *typedReader) (int64, error) {
	db.explainActual.beginFrame()
	defer db.explainActual.endFrame()
	s := q.setop
	if s == nil {
		return db.appendSelect(q.sel, dest, outer, params, ctes, reader)
	}
	if !s.hasSetWindow() {
		return db.appendUnionArms(s, dest, outer, params, ctes)
	}
	w, cost, err := db.typedUnionWindow(s, dest.types, outer, params, ctes)
	if err != nil {
		return 0, err
	}
	w.appendTo(dest)
	return cost, nil
}

func (s *setOpPlan) hasSetWindow() bool {
	return len(s.order) != 0 || s.limit != nil || s.offset != nil
}

func (db *engine) appendUnionArms(s *setOpPlan, dest *typedRelation, outer []storedRow, params []Value, ctes cteCtx) (int64, error) {
	start := dest.n
	left, err := db.appendQuery(&s.lhs, dest, outer, params, ctes, nil)
	if err != nil {
		return 0, err
	}
	right, err := db.appendQuery(&s.rhs, dest, outer, params, ctes, nil)
	if err != nil {
		return 0, err
	}
	db.explainActual.output(setOpNodeName(s.op), int64(dest.n-start))
	db.explainActual.recordParent(setOpNodeName(s.op), left+right)
	db.laneTools().typed.unionAll++
	return left + right, nil
}

// Each window owns just its subtree. A sibling may already have written
// rows into the parent's destination. Keep positions local to this input.
type unionWindow struct {
	source       *typedRelation
	start, count int
	order        []int
}

func (w *unionWindow) position(i int) int {
	if w.order != nil {
		return w.order[w.start+i]
	}
	return w.start + i
}

func (db *engine) typedUnionWindow(s *setOpPlan, types []colType, outer []storedRow, params []Value, ctes cteCtx) (unionWindow, int64, error) {
	src := &typedRelation{types: types}
	cost, err := db.appendUnionArms(s, src, outer, params, ctes)
	if err != nil {
		return unionWindow{}, 0, err
	}
	start, end := windowBounds(int64(src.n), s.limit, s.offset)
	w := unionWindow{source: src, start: int(start), count: int(end - start)}
	if len(s.order) > 0 {
		// The ordinary set operation charges every key after both arms,
		// including when the requested window is empty.
		m := db.session.newMeter()
		m.Accrued = cost
		w.order, err = src.orderPrefix(s.order, nil, src.n, start, end, m)
		if err != nil {
			return unionWindow{}, 0, err
		}
		cost = m.Accrued
		db.laneTools().typed.ordered++
		db.explainActual.output("Sort", int64(src.n))
		db.explainActual.recordParent("Sort", cost)
	}
	if s.limit != nil || s.offset != nil {
		db.explainActual.output("Limit", end-start)
		db.explainActual.recordParent("Limit", cost)
	}
	// The set operation transfers the surviving rows' reservations.
	// Release the rest before a subsequent arm or reader can run.
	if acct := db.session.queryAccount(); acct.active() && w.count != src.n {
		dropped := src.measure(nil, nil)
		for i := range w.count {
			dropped -= src.sizeAt(w.position(i), nil)
		}
		acct.release(dropped)
	}
	return w, cost, nil
}

func (w *unionWindow) appendTo(dest *typedRelation) {
	src := w.source
	if w.order == nil && w.count == src.n {
		if dest.n == 0 {
			*dest = *src
		} else {
			dest.appendDense(src, nil)
		}
		return
	}
	for i := range w.count {
		pos := w.position(i)
		b := &src.blocks[pos/typedBatchRows]
		cols, at := dest.appendSlot()
		for j := range cols {
			cols[j].copySlot(at, &b.columns[j], pos%typedBatchRows)
		}
	}
}

// At a row result boundary expand only the requested positions.
func (db *engine) typedUnionResult(s *setOpPlan, types []colType, outer []storedRow, params []Value, ctes cteCtx) (selectResult, error) {
	w, cost, err := db.typedUnionWindow(s, types, outer, params, ctes)
	if err != nil {
		return selectResult{}, err
	}
	rows := make([][]Value, w.count)
	buf := relationBuffer{native: w.source}
	for i := range rows {
		rows[i] = buf.row(w.position(i))
	}
	return selectResult{columnNames: s.columnNames, columnTypes: s.columnTypes, rows: rows, cost: cost}, nil
}

// A scan can rewind provisional output and uses its own width and offsets.
// A later arm, or one subject to widening, needs a fresh scan target.
func (dest *typedRelation) scanTarget(p *selectPlan) *typedRelation {
	for j, t := range p.columnTypes {
		if t.kind == rtInt && t.intTy != dest.types[j].Scalar {
			types := append([]colType(nil), dest.types...)
			for k, src := range p.columnTypes {
				if src.kind == rtInt {
					types[k].Scalar = src.intTy
				}
			}
			return &typedRelation{types: types}
		}
	}
	if dest.n != 0 {
		return &typedRelation{types: dest.types}
	}
	return dest
}

// Append a dense run from immutable owned blocks. Whole, aligned blocks
// can share column payloads. Keep the tail private because a later arm
// may fill it, and repack when integer slots need widening.
func (dest *typedRelation) appendDense(src *typedRelation, projection []int) {
	share := dest.n%typedBatchRows == 0
	for j := range dest.types {
		column := j
		if projection != nil {
			column = projection[j]
		}
		if dest.types[j].Scalar != src.types[column].Scalar {
			share = false
			break
		}
	}
	if share && projection == nil {
		dest.blocks = append(dest.blocks, src.blocks...)
		dest.n += src.n
		return
	}
	for _, b := range src.blocks {
		if share && projection != nil && b.rows == typedBatchRows {
			cols := make([]batchColumn, len(projection))
			for j, c := range projection {
				cols[j] = b.columns[c]
			}
			dest.blocks = append(dest.blocks, typedBlock{columns: cols, rows: b.rows})
			dest.n += b.rows
			continue
		}
		for first := 0; first < b.rows; {
			cols, at, n := dest.appendRun(b.rows - first)
			for j := range cols {
				column := j
				if projection != nil {
					column = projection[j]
				}
				for i := range n {
					cols[j].copySlot(at+i, &b.columns[column], first+i)
				}
			}
			first += n
		}
	}
}
