package jed

import "math"

// The two streaming drives share the same speculative window. No row,
// meter step or position in the range cursor is committed by preparing it.
type typedScan struct {
	profile *pipelineCosts
	typedExpressions
	filter               *leafPredicate
	output               []typedOutput
	unused               []int // bare pipeline outputs requiring only validation
	maxCost, projectCost int64
	offset, stop         int64
	node                 *pnode
	bound                bool
	first, left          int
	charges              [typedBatchRows]int64
}

type typedOutput struct {
	expr *typedExpr
	test *leafPredicate
}

func compileTypedScan(plan *selectPlan, store *tableStore, env *evalEnv, offset int64, demand projectionDemand) *typedScan {
	if store.paging == nil || plan.distinct || plan.distinctOn != 0 || len(plan.projections) > maxTypedSlots {
		return nil
	}
	types, mask := store.colTypes, plan.relMasks[0]
	s := compileTypedWhere(plan, types, env)
	if s == nil {
		return nil
	}
	s.offset = offset
	s.maxCost += costs.StorageRowRead + costs.RowProduced
	if plan.limit != nil {
		s.stop = satAddInt64(offset, *plan.limit)
	}
	s.output = make([]typedOutput, len(plan.projections))
	for j, e := range plan.projections {
		if demand.unused(j, e) {
			s.unused = append(s.unused, e.index)
			continue
		}
		o := &s.output[j]
		switch e.kind {
		case reAnd, reOr, reNot, reCompare, reIsNull, reLike:
			o.test = s.predicate(e, types, mask, env, false, &s.maxCost)
			o.expr = s.add(layoutBool)
			if o.test == nil || o.expr == nil {
				return nil
			}
		default:
			o.expr = s.bindProjection(e, types, env)
			if o.expr == nil {
				return nil
			}
			s.projectCost += o.expr.cost
		}
	}
	s.filter.useDecodedIntegers(&s.typedExpressions)
	s.maxCost += s.projectCost + s.branchBound
	return s
}

// The scan already loaded projected inputs. A predicate can read their
// slots instead of unpacking a second copy of the same stored column.
func (p *leafPredicate) useDecodedIntegers(program *typedExpressions) {
	if p == nil {
		return
	}
	if p.left != nil {
		p.left.useDecodedIntegers(program)
		p.right.useDecodedIntegers(program)
	} else if p.kind == reCompare && p.computed == nil && p.bytes == nil && !p.floating {
		if x := program.boundInput(p.column); x != nil {
			p.computed = &typedComparison{left: x, integer: &p.test}
		}
	}
}

// With no projections, prepare produces just the WHERE selection and
// each row's predicate cost. A direct fold can share these with its callbacks.
func compileTypedWhere(plan *selectPlan, types []colType, env *evalEnv) *typedScan {
	s := &typedScan{stop: math.MaxInt64}
	if plan.filter != nil {
		s.filter = s.predicate(plan.filter, types, plan.relMasks[0], env, true, &s.maxCost)
		if s.filter == nil {
			return nil
		}
	}
	s.batch.perRow = &s.charges
	return s
}

func (s *typedScan) selectedAt(i int) bool {
	j := i - s.first
	return s.batch.selected[j/64]&(uint64(1)<<(63-j%64)) != 0
}

func (s *typedScan) acceptsLeaf(n *pnode) bool {
	if n.packed == nil {
		return false
	}
	l := n.packed.dirs
	// No value lane is needed, but skipping a bare projection must
	// never hide validation errors or reads of deferred payloads.
	for _, j := range s.unused {
		t := &n.packed.colTypes[j]
		if class, ok := typedValueLayout(t); ok && l.acceptsTyped(j, class) {
			continue
		}
		if !leafBinaryKey(t) || t.Host.class() != layoutVarbytes || t.Host.valueKind != 0 ||
			t.Host.storedValid != nil || !l.groupSpans(j, t) {
			return false
		}
	}
	if !s.accepts(l) || s.filter != nil && !s.filter.bind(l) {
		return false
	}
	for j := range s.output {
		o := &s.output[j]
		if o.test != nil && !o.test.bind(l) {
			return false
		}
	}
	return true
}

func (s *typedScan) prepare(first, rows int, reverse bool, passed int64) bool {
	l := s.node.packed.dirs
	s.load(l, first, rows)
	if s.batch.perRow != nil {
		clear(s.charges[:rows])
	}
	b := predicateBatch{regions: l.regions, first: first, rows: rows, native: &s.batch, perRow: s.batch.perRow}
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
				s.batch.columns[o.expr.slot].storeTruth(o.test.eval(&b, &active, count))
				if b.failed {
					return false
				}
			} else if o.expr != nil && o.expr.eval(&s.batch, &active) == nil {
				return false
			}
		}
	}
	s.batch.extra += b.charge
	s.first, s.left = first, rows
	return true
}

func (s *typedScan) row(i int, row []Value) []Value {
	if row == nil {
		row = make([]Value, len(s.output))
	}
	for j := range s.output {
		row[j] = s.batch.columns[s.output[j].expr.slot].value(i)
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
			row := fr.take(cur.reverse)
			i := row - s.first
			s.left--
			charge += costs.StorageRowRead + s.charges[i]
			if !s.selectedAt(row) {
				continue
			}
			(*passed)++
			if *passed <= s.offset {
				continue
			}
			if s.profile != nil {
				s.profile.addScan(j+1, charge)
				s.profile.outputCost += costs.RowProduced + s.projectCost
			}
			m.chargeStepsBeforeCheckpoint(j+1, charge+costs.RowProduced+s.projectCost)
			return i, true, nil
		}
		if s.profile != nil {
			s.profile.addScan(n, charge)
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
	} else if s := compileTypedScan(plan, store, env, offset, nil); s != nil {
		return s, nil
	} else {
		return nil, compileLeafStream(plan, store, env)
	}
	return compileTypedScan(plan, store, env, offset, nil), nil
}
