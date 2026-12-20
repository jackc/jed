package jed

// Check the whole tree before either arm can run. The ordinary combine
// owns conversions, matching, and set-level ordering and windowing.
func (db *engine) unionSchema(s *setOpPlan) []colType {
	if s.op != setOpUnion || !s.all || len(s.order) != 0 || s.limit != nil || s.offset != nil ||
		s.lhsConvert != nil || s.rhsConvert != nil {
		return nil
	}
	left := db.relationSchema(&s.lhs)
	if left == nil {
		return nil
	}
	right := db.relationSchema(&s.rhs)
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
func (db *engine) appendQuery(q *queryPlan, dest *typedRelation, outer []storedRow, params []Value, ctes cteCtx) (int64, error) {
	s := q.setop
	if s == nil {
		return db.appendSelect(q.sel, dest, outer, params, ctes)
	}
	left, err := db.appendQuery(&s.lhs, dest, outer, params, ctes)
	if err != nil {
		return 0, err
	}
	right, err := db.appendQuery(&s.rhs, dest, outer, params, ctes)
	if err != nil {
		return 0, err
	}
	db.laneTools().typed.unionAll++
	return left + right, nil
}

// A scan can rewind provisional output and uses its own width and offsets.
// A later arm, or one subject to widening, needs a fresh scan target.
func (dest *typedRelation) scanTarget(p *selectPlan) *typedRelation {
	for j, t := range p.columnTypes {
		if t.kind == rtInt && t.intTy != dest.types[j].Scalar {
			return &typedRelation{types: batchSchema(p)}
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
func (dest *typedRelation) appendDense(src *typedRelation, projection []*rExpr) {
	share := dest.n%typedBatchRows == 0
	for j := range dest.types {
		column := j
		if projection != nil {
			column = projection[j].index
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
			for j, e := range projection {
				cols[j] = b.columns[e.index]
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
					column = projection[j].index
				}
				for i := range n {
					cols[j].copySlot(at+i, &b.columns[column], first+i)
				}
			}
			first += n
		}
	}
}
