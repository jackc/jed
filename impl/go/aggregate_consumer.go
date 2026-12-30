package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// The packed and projected adapters share hostFoldWindow's expression
// slots, FILTERs and arithmetic. A projected reader already has input
// columns in the correct physical order, including on a reverse scan.
type aggregateConsumer struct {
	*hostFoldWindow
	host    *hostBatch
	args    [][]consumerArgument
	checks  []argumentCheck
	bound   int64
	ordered int64
}

type consumerArgument struct {
	column   *typedExpr
	constant Value
}

type argumentCheck struct {
	expr   *typedExpr
	active *[4]uint64
}

// Bind against the immediate source's ordinals. The reader adds group
// keys afterwards, so never retain a pointer into the growing slot array.
func (r *typedReader) bindConsumer(types []colType) bool {
	if !r.borrowInputs {
		return false
	}
	specs := r.plan.aggSpecs
	b := bindFoldBatch(nil, specs, r.env.exec.session.env.hosts, types, r.env, true)
	if b == nil || len(b.outputs) != len(specs) {
		return false
	}
	w := &hostFoldWindow{typedExpressions: &r.typedExpressions, roots: make([]*typedExpr, len(specs))}
	if !w.bindOperands(b, types, specs, r.env, false) {
		return false
	}
	// A reader commits the entire window or declines before publishing
	// any part of it. Only the direct visitor needs per-row prefix costs.
	w.batch.perRow = nil
	c := &aggregateConsumer{hostFoldWindow: w, host: b}
	if len(b.slots) > 0 {
		if !c.bindArguments(types, r.env) {
			return false
		}
		c.bound = b.foldBound(specs, types, nil, false)
		if c.bound == 0 {
			return false
		}
		// Only FILTER windows already include transition costs in
		// foldBound. The packed scan pays plain transitions separately.
		if b.selections == nil {
			c.bound += costs.AggregateAccumulate * int64(len(specs))
			if c.bound > math.MaxInt64/typedBatchRows {
				return false
			}
		}
	}
	r.roots = make([]*typedExpr, len(specs))
	for j := range specs {
		s, out, x := &specs[j], &b.outputs[j], w.roots[j]
		r.cost += costs.AggregateAccumulate + out.units
		class := layoutInt32
		switch {
		case x == nil:
			// A filtered star only needs a private validity bitmap.
			r.operands[j] = colType{Scalar: scalarInt32}
		case out.direct != nil:
			r.operands[j] = out.direct.typed.result.colType()
		case s.operand.kind == reColumn:
			r.operands[j] = types[s.operand.index]
		default:
			t, ok := s.expressionType()
			if !ok {
				return false
			}
			r.operands[j] = t
		}
		if x != nil {
			class = r.batch.columns[x.slot].class
			if !batchReduction(s, &r.operands[j]) || s.plan == planSumInt && class == layoutInt64 {
				return false
			}
		}
		if s.filter != nil {
			x = r.addSlot(class, true)
			if x == nil {
				return false
			}
		}
		r.roots[j] = x
		r.bindExtremum(j, x)
	}
	r.consumer = c
	return true
}

func (c *aggregateConsumer) bindArguments(types []colType, env *evalEnv) bool {
	b := c.host
	c.args = make([][]consumerArgument, len(b.slots))
	for i := range b.slots {
		slot := &b.slots[i]
		args := make([]consumerArgument, len(slot.node.sargs))
		for j, a := range slot.node.sargs {
			form := slot.typed.laneArgs[j]
			if !(layoutClasses[form.class].integer || form.class == layoutFloat32 || form.class == layoutFloat64 || form.class == layoutBool) {
				return false
			}
			if a.kind == reColumn || !triviallyEvaluable(a) {
				// A hit must settle its argument work even on a later
				// handover. Leave variable-price branches to ordered calls.
				bound := c.branchBound
				x := c.bindValue(a, types, env)
				if x == nil || c.branchBound != bound {
					return false
				}
				args[j].column = x
				slot.argCost += x.cost
				if x.left != nil || x.branch != nil {
					active := &c.batch.selected
					if slot.filtered {
						active = &b.selections[slot.operand].selected
					}
					c.checks = append(c.checks, argumentCheck{x, active})
				}
			} else {
				if unfetchedArg(a, nil, env) {
					return false
				}
				v, err := a.eval(nil, env, &b.scratch)
				if err != nil {
					return false
				}
				args[j].constant, _ = coerceSigArg(slot.node.hostArgs()[j], v)
			}
		}
		out := &b.outputs[slot.operand]
		out.units = satAddInt64(out.units, slot.argCost)
		c.args[i] = args
	}
	return true
}

// Make the same compact mapping as a packed gather. A callback owns
// writable copies of its arguments, never the reader's borrowed lanes.
func (s *hostBatchSlot) stageColumns(args []consumerArgument, batch *typedBatch, active [4]uint64) {
	strict := s.node.hostStrict(s.typed)
	if strict {
		for _, arg := range args {
			if arg.column != nil {
				col := &batch.columns[arg.column.slot]
				for j := range active {
					active[j] &^= binary.BigEndian.Uint64(col.nulls[8*j:])
				}
			} else if arg.constant.IsNull() {
				clear(active[:])
			}
		}
	}
	s.member = laneBuffer(s.member, batch.rows)
	var positions [typedBatchRows]uint8
	n := s.numberPositions(active, &positions)
	s.staged, s.stagedN = true, n
	if n == 0 {
		return
	}
	s.lanes.prepareArgs(len(args))
	for j, arg := range args {
		l, form := &s.lanes.args[j], s.typed.laneArgs[j]
		l.reset()
		var col *batchColumn
		if arg.column != nil {
			col = &batch.columns[arg.column.slot]
		}
		if !strict {
			for i, pos := range s.member {
				if pos >= 0 && (col != nil && col.missing(i) || col == nil && arg.constant.IsNull()) {
					if l.Nulls == nil {
						s.lanes.nulls[j] = zeroed(s.lanes.nulls[j], n)
						l.Nulls = s.lanes.nulls[j]
					}
					l.Nulls[pos] = true
				}
			}
		}
		if col != nil && col.class == form.class && col.class != layoutBool {
			l.copyNumeric(col, batch.rows, positions[:n])
			continue
		}
		for k := range n {
			v := arg.constant
			if col != nil {
				i := k
				if n != batch.rows {
					i = int(positions[k])
				}
				v, _ = coerceSigArg(s.node.hostArgs()[j], col.value(i))
			}
			l.appendNullable(form, v)
		}
	}
}

// Keep the host's ordinary prefix/error protocol. Only the gather
// differs from a packed scan. Repeated consumers may already have a
// staged argument tuple or borrow an earlier immutable result.
func (c *aggregateConsumer) prefetch(env *evalEnv, m *costMeter) bool {
	b := c.host
	// Check all selected argument expressions before submitting even
	// the first callback. A trap leaves the original row and operand
	// order intact, including an earlier callback error.
	for _, check := range c.checks {
		if check.expr.eval(&c.batch, check.active) == nil {
			return false
		}
	}
	for i := range b.slots {
		s := &b.slots[i]
		if s.disabled {
			return false
		}
		if !s.staged && (s.repeated == nil || s.repeated.origin == nil || s.repeated.valid != c.batch.rows) {
			active := c.batch.selected
			if s.filtered {
				active = b.selections[s.operand].selected
			}
			s.stageColumns(c.args[i], &c.batch, active)
		}
		s.prefetch(0, nil, nil, c.batch.rows, env, &b.scratch, m, 0, false, hostInputMask{})
		if s.disabled || s.err != nil || s.valid != c.batch.rows {
			return false
		}
	}
	return true
}

// Independent masks become private column views for the existing
// grouped and whole-table reducers. The group admission mask remains
// untouched, even for rows where every FILTER rejects the input.
func (r *typedReader) evaluateAggregates(active *[4]uint64, m *costMeter, available int64) bool {
	c := r.consumer
	if c == nil {
		return r.evaluate(active)
	}
	b := c.host
	b.reset()
	for j := range b.slots {
		b.slots[j].origin = nil
		b.slots[j].staged = false
	}
	r.batch.selected = *active
	n := selectedCount(active)
	if c.bound != 0 && int64(n)*c.bound >= available {
		return false
	}
	if !c.selectInputs(b, predicateBatch{rows: r.batch.rows, native: &r.batch}, n) || !c.prefetch(r.env, m) || !c.evaluateInputs(b) {
		return false
	}
	for j := range b.selections {
		sel := &b.selections[j]
		if sel.filter == nil {
			continue
		}
		dst := &r.batch.columns[r.roots[j].slot]
		if x := c.roots[j]; x != nil {
			*dst = r.batch.columns[x.slot]
		} else {
			clear(dst.nulls[:])
		}
		for k, word := range sel.selected {
			nulls := dst.nulls[8*k:]
			binary.BigEndian.PutUint64(nulls, binary.BigEndian.Uint64(nulls)|^word)
		}
		skipped := int64(n - selectedCount(&sel.selected))
		r.batch.extra -= skipped * (costs.AggregateAccumulate + b.outputs[j].units)
	}
	return true
}

func (r *typedReader) evaluateBlock(active *[4]uint64, m *costMeter) bool {
	left, limited := m.headroom()
	if !limited {
		left = math.MaxInt64
	}
	return r.evaluateAggregates(active, m, left)
}

func (r *typedReader) hasCallbacks() bool {
	return r.consumer != nil && len(r.consumer.host.slots) != 0
}

// Ordered pulls revisit just the passing positions of the uncommitted
// window. Once those are exhausted the cursor is past the prefetch.
func (c *aggregateConsumer) nextAnswer() *hostBatch {
	b := c.host
	for j, word := range c.batch.selected {
		if word != 0 {
			bit := bits.LeadingZeros64(word)
			c.batch.selected[j] &^= uint64(1) << (63 - bit)
			b.row = j*64 + bit
			return b
		}
	}
	return nil
}

// A sealed reader normally discards a failed admission and starts over.
// Before submitting any calls, prove that the resident map, key spool and
// output can all fit, even if every row starts a new group. These bounds
// are private probes. The existing state and output owners still charge
// actual sizes. Each selected payload can occur once in each of the three
// owners, and its hash work is bounded by its length in bytes.
func (r *typedReader) callbackGroupsFit(g *pipelineGroups) bool {
	payload := r.extremumPayload()
	for i, j := range r.plan.groupKeys {
		if j >= len(r.source.types) {
			// Fixed-width decorations need only the already counted
			// value slot. Other layouts can grow during the key pass.
			x := g.keyExprs.roots[i]
			if !layoutClasses[r.batch.columns[x.slot].class].integer {
				return false
			}
			continue
		}
		t := &r.source.types[j]
		if leafTextKey(t) || typedHostSpan(t) || fixedDecimalColumn(t) {
			payload = saturatingCostAdd(payload, r.columnPayload(j))
			continue
		}
		if !(leafIntegerLayout(t) || leafFloatType(t) || leafBool(t)) {
			return false
		}
	}
	n := int64(r.count)
	charge := r.consumer.bound + g.keyExprs.cost + costs.StateEntry
	hash := saturatingCostMul(payload, costs.HashKey)
	if g.meter.pendingTrips(saturatingCostAdd(saturatingCostMul(n, charge), hash)) {
		return false
	}
	growth := r.callbackGrowth()
	entry := g.base + growth
	keys := memoryRow + int64(len(g.keys))*memoryValue
	output := keys + int64(len(r.roots))*memoryValue + growth
	if g.bounded && n*max(entry, output) > int64(g.env.exec.session.workMem)-payload {
		return false
	}
	if b := g.buffered; b != nil {
		free := b.free - b.decoration
		if g.bounded && b.decoration != 0 && r.retained > free {
			return false
		}
		return n*(entry+keys+output) <= free-saturatingCostMul(payload, 3)
	}
	return true
}

// Each retained extremum is one of its input values. Summing the
// selected payload bounds every group together, including prefixes.
func (r *typedReader) extremumPayload() int64 {
	var size int64
	for _, s := range r.plan.aggSpecs {
		if (s.plan == planMin || s.plan == planMax) && s.operand.kind == reColumn {
			size = saturatingCostAdd(size, r.columnPayload(s.operand.index))
		}
	}
	return size
}

// The prefix bound for each exact sum also covers the final result,
// including an average's fractional digits.
func (r *typedReader) callbackGrowth() int64 {
	var size int64
	for j, spec := range r.plan.aggSpecs {
		if spec.plan == planSumDecimal || spec.plan == planAvg {
			size += decimalPrefixBytes(&r.operands[j])
		}
	}
	return size
}
