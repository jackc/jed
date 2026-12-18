package jed

import "math"

// The two streaming drives share the same speculative window. No row,
// meter step or position in the range cursor is committed by preparing it.
type typedScan struct {
	typedExpressions
	filter               *leafPredicate
	output               []typedOutput
	maxCost, projectCost int64
	offset, stop         int64
	node                 *pnode
	bound                bool
	first, left          int
	charges              [typedBatchRows]int64
}

type typedOutput struct {
	expr  *typedExpr
	test  *leafPredicate
	truth leafTruth
	text  int
}

func compileTypedScan(plan *selectPlan, store *tableStore, env *evalEnv, offset int64) *typedScan {
	if store.paging == nil || plan.distinct || plan.distinctOn != 0 || len(plan.projections) > maxTypedSlots {
		return nil
	}
	types, mask := store.colTypes, plan.relMasks[0]
	s := &typedScan{offset: offset, stop: math.MaxInt64, maxCost: costs.StorageRowRead + costs.RowProduced}
	if plan.limit != nil {
		s.stop = satAddInt64(offset, *plan.limit)
	}
	if plan.filter != nil {
		s.filter = s.predicate(plan.filter, types, mask, env, true, &s.maxCost)
		if s.filter == nil {
			return nil
		}
	}
	s.output = make([]typedOutput, len(plan.projections))
	for j, e := range plan.projections {
		o := &s.output[j]
		switch e.kind {
		case reAnd, reOr, reNot, reCompare, reIsNull, reLike:
			o.test = s.predicate(e, types, mask, env, false, &s.maxCost)
			if o.test == nil {
				return nil
			}
		default:
			if e.kind == reColumn && leafTextKey(&types[e.index]) {
				o.text = e.index
				continue
			}
			o.expr = s.bind(e, types, env)
			if o.expr == nil {
				return nil
			}
			s.projectCost += o.expr.cost
		}
	}
	s.maxCost += s.projectCost
	return s
}

func (s *typedScan) acceptsLeaf(n *pnode) bool {
	if n.packed == nil {
		return false
	}
	l := n.packed.dirs
	if !s.accepts(l) || s.filter != nil && !s.filter.bind(l) {
		return false
	}
	for j := range s.output {
		o := &s.output[j]
		if o.test != nil {
			if !o.test.bind(l) {
				return false
			}
		} else if o.expr == nil && !inlineTextRegion(&l.regions[o.text], l.dw) {
			return false
		}
	}
	return true
}

func (s *typedScan) prepare(first, rows int, reverse bool, passed int64) bool {
	l := s.node.packed.dirs
	s.load(l, first, rows)
	clear(s.charges[:rows])
	b := predicateBatch{regions: l.regions, first: first, rows: rows, native: &s.batch, perRow: &s.charges}
	var active [4]uint64
	selectionWords(&active, nil, rows, false)
	if s.filter != nil {
		active = s.filter.eval(&b, &active, rows).yes
		if b.failed {
			return false
		}
	}
	s.batch.selected = active
	// The cursor still counts OFFSET rows as matches. Projection sees
	// only those matches inside the window, in either scan direction.
	if passed < s.offset || s.stop-passed < int64(rows) {
		for j := range rows {
			i := j
			if reverse {
				i = rows - 1 - j
			}
			bit := uint64(1) << (63 - i%64)
			if active[i/64]&bit != 0 {
				passed++
				if passed <= s.offset || passed > s.stop {
					active[i/64] &^= bit
				}
			}
		}
	}
	if count := selectedCount(&active); count != 0 {
		for j := range s.output {
			o := &s.output[j]
			if o.test != nil {
				o.truth = o.test.eval(&b, &active, count)
				if b.failed {
					return false
				}
			} else if o.expr != nil && o.expr.eval(&s.batch, &active) == nil {
				return false
			}
		}
	}
	s.first, s.left = first, rows
	return true
}

func (s *typedScan) row(i int, row []Value) []Value {
	if row == nil {
		row = make([]Value, len(s.output))
	}
	for j := range s.output {
		o := &s.output[j]
		switch {
		case o.expr != nil:
			row[j] = s.batch.columns[o.expr.slot].value(i)
		case o.test != nil:
			bit := uint64(1) << (63 - i%64)
			yes, no := o.truth.yes[i/64]&bit, o.truth.no[i/64]&bit
			if yes|no != 0 {
				row[j] = BoolValue(yes != 0)
			} else {
				row[j] = NullValue()
			}
		default:
			l := s.node.packed.dirs
			if payload := tupleText(&l.regions[o.text], s.first+i, l.dw); payload != nil {
				row[j] = TextValue(string(payload))
			} else {
				row[j] = NullValue()
			}
		}
	}
	return row
}

// handled=false leaves the next record to ordinary evaluation. A negative index
// with handled=true means exhaustion. Recheck shared headroom after every
// yield, even when part of the previous window is still available.
func (s *typedScan) next(cur *rangeCursor, passed *int64, m *costMeter) (index int, handled bool, err error) {
	for {
		fr, err := cur.nextLeaf()
		if err != nil || fr == nil {
			return -1, true, err
		}
		if fr.node != s.node {
			s.node = fr.node
			s.left = 0
			s.bound = s.acceptsLeaf(fr.node)
		}
		if !s.bound {
			return -1, false, nil
		}
		n := m.stepsBeforeCheckpoint(min(typedBatchRows, fr.hi-fr.lo), s.maxCost)
		if n == 0 {
			s.left = 0
			return -1, false, nil
		}
		if s.left == 0 {
			first := fr.lo
			if cur.reverse {
				first = fr.hi - n
			}
			if !s.prepare(first, n, cur.reverse, *passed) {
				// Avoid speculating on the same failing suffix repeatedly.
				s.bound = false
				return -1, false, nil
			}
		}
		n = min(n, s.left)
		var charge int64
		for j := 0; j < n; j++ {
			i := fr.take(cur.reverse) - s.first
			s.left--
			charge += costs.StorageRowRead + s.charges[i]
			if s.batch.selected[i/64]&(uint64(1)<<(63-i%64)) == 0 {
				continue
			}
			(*passed)++
			if *passed <= s.offset {
				continue
			}
			m.chargeStepsBeforeCheckpoint(j+1, charge+costs.RowProduced+s.projectCost)
			return i, true, nil
		}
		m.chargeStepsBeforeCheckpoint(n, charge)
	}
}

func bindStreamingScan(plan *selectPlan, store *tableStore, env *evalEnv, offset int64) (*typedScan, *leafStream) {
	if projectsOnlyColumns(plan) {
		if plan.filter == nil {
			return nil, nil
		}
		if s := compileLeafStream(plan, store, env); s != nil {
			return nil, s
		}
	} else if s := compileTypedScan(plan, store, env, offset); s != nil {
		return s, nil
	} else {
		return nil, compileLeafStream(plan, store, env)
	}
	return compileTypedScan(plan, store, env, offset), nil
}
