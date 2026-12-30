package jed

import "math"

// Both an inline projection and a packed scan own the cursor and
// accumulators. They supply the same slots to this consumer. A failed
// window leaves the ordered visitor at its first uncommitted row.
type aggregateWindow struct {
	reader  *typedReader
	groups  *pipelineGroups
	accs    []*acc
	reuse   aggregateReuse
	pending *aggregateConsumer
}

func newAggregateWindow(r *typedReader, g *pipelineGroups, accs []*acc, m *costMeter) aggregateWindow {
	s := aggregateWindow{reader: r, groups: g, accs: accs}
	if accs != nil {
		s.reuse = sharedAggregates(r.plan.aggSpecs, r.roots, m, false)
		if !m.canBatchCosts() {
			r.stagePipelineTotals(accs)
		}
	}
	return s
}

// Prove the window can commit before moving the cursor. The ordered
// visitor inherits submitted answers if a later probe declines.
func (s *aggregateWindow) prepare(active *[4]uint64, kept int, m *costMeter, left int64) bool {
	r := s.reader
	if left <= 0 || s.groups != nil && !s.groups.evaluateKeys(r, active) {
		return false
	}
	if r.hasCallbacks() {
		s.pending = r.consumer
	}
	if !r.evaluateAggregates(active, m, left) {
		r.env.exec.laneTools().typed.replayed++
		return false
	}
	left -= r.expressionCost(kept)
	if left <= 0 {
		r.env.exec.laneTools().typed.replayed++
		return false
	}
	if s.groups != nil {
		if !s.groups.prepare(r, *active, kept, left) {
			r.env.exec.laneTools().typed.declinedBudget++
			return false
		}
	} else if r.extrema != nil && !r.extrema.probe(*active, s.accs, nil, left) {
		r.env.exec.laneTools().typed.replayed++
		return false
	}
	s.pending = nil
	return true
}

func (s *aggregateWindow) accumulate(active *[4]uint64, kept int, m *costMeter) error {
	if s.groups != nil {
		return s.groups.accumulate(s.reader, kept)
	}
	return s.reader.reduceBatch(s.accs, active, kept, m, s.reuse)
}

func bindAggregateScan(p *selectPlan, env *evalEnv, types []colType, accs []*acc, m *costMeter, charge *stateCharge, bounded bool) *aggregateWindow {
	r := bindTypedReader(p, env, types)
	if r == nil || r.consumer == nil || r.needsOrderedFilter(p.filter) {
		return nil
	}
	var groups *pipelineGroups
	if len(p.groupKeys) != 0 {
		g := newBatchGroups(p, env, m, bounded)
		g.charge = charge
		if !g.bind(r, types) {
			return nil
		}
		groups = &g
	}
	// These slots normally borrow the upstream block. This producer
	// instead decodes each referenced input into its own scratch.
	for _, in := range r.inputs {
		c := &r.batch.columns[in.expr.slot]
		if c.class != layoutVarbytes && c.class != layoutDecimal && !c.init(c.class) {
			if groups != nil {
				groups.fold.releaseDense()
			}
			return nil
		}
	}
	s := newAggregateWindow(r, groups, accs, m)
	return &s
}

func (s *aggregateWindow) fold(l *paxLeaf, first, n int, m *costMeter, coverage *leafCoverage) (kept int, filterCost int64, ok bool, err error) {
	r := s.reader
	r.loadMeasured(l, first, n, coverage)
	var active [4]uint64
	selectionWords(&active, nil, n, false)
	if r.filter != nil {
		b := predicateBatch{rows: n, native: &r.batch}
		active = r.filter.eval(&b, &active, n).yes
		if b.failed {
			return 0, 0, false, nil
		}
		filterCost = b.charge + r.batch.extra
		r.batch.extra = 0
	}
	kept = selectedCount(&active)
	if kept == 0 {
		m.Charge(filterCost)
		return 0, filterCost, true, nil
	}
	left, limited := m.headroom()
	if !limited {
		left = math.MaxInt64
	}
	if !s.prepare(&active, kept, m, left-filterCost) {
		return 0, 0, false, nil
	}
	m.Charge(filterCost)
	return kept, filterCost, true, s.accumulate(&active, kept, m)
}
