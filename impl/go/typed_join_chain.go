package jed

// A complete physical prefix supplies the same logical columns to a
// subsequent join as it supplies to projection or aggregation. Only the
// last step binds the downstream consumer.
type typedJoinChain struct {
	types   []colType
	steps   []*typedLoop
	reader  *typedReader
	storage *columnBuffers
}

// A projected input can borrow a sparse selection from a CTE. A loop
// iterates every position in its blocks, so pack just the survivors into
// the admitted spool. Byte spans stay borrowed from the original owner.
func (r *typedReader) compactJoinInput() {
	if r.count == r.source.n {
		return
	}
	out := &typedRelation{types: r.source.types}
	for pos := range r.source.n {
		if r.selectedAt(pos) {
			cols, at := out.appendSlot()
			for j := range cols {
				c, i := r.source.slot(pos, j)
				cols[j].copySlot(at, c, i)
			}
		}
	}
	r.source, r.selected = out, nil
}

// The same binder handles binary loops, authored eager loops and
// physical chains. Binary hash joins retain their positional reductions.
func (db *engine) bindJoinChain(p *selectPlan, env *evalEnv, m *costMeter, project, eager bool) *typedJoinChain {
	n := len(p.rels)
	if n < 2 || len(p.joins)+1 != n || p.phys.joinPkOrdered || !p.isAgg && !project ||
		db.laneTools().relationsOff || !m.canBatchCosts() && db.laneTools().ceilingOff ||
		p.whereContradiction() || logicalJoinRowWidth(p) > maxTypedSlots || !typedConsumerShape(p, env, m) {
		return nil
	}
	physical := n > 2 && !eager
	if physical {
		if len(p.phys.joinSteps)+1 != n || len(p.phys.relationOrder) != n {
			return nil
		}
	} else if p.phys.hashJoin != nil || n > 2 && (len(p.phys.joinSteps) > 0 || len(p.phys.relationOrder) > 0) {
		return nil
	}
	types := db.loopTypes(p, env, eager)
	if types == nil {
		return nil
	}
	reader := bindTypedReader(p, env, types)
	if reader == nil {
		return nil
	}
	stream := physical && streamIndexedChain(p, p.phys.relationOrder)
	chain := &typedJoinChain{types: types, reader: reader, steps: make([]*typedLoop, n-1)}
	for i := range p.joins {
		inner := physicalRelOrdinal(p, i+1)
		indices := []int{i}
		if physical {
			indices = p.phys.joinSteps[i].onIndices
		}
		if left, right := blockingStepKinds(p, indices); right || left && n == 2 && inner == 0 {
			return nil
		}
		for _, k := range indices {
			if on := p.joinOn(k); on != nil && !pushdownSafe(on) {
				return nil
			}
		}
		// Binary and streaming loops read the original driver. Staged
		// physical chains place it into a full-width prefix. An eager
		// authored loop grows that prefix one relation at a time.
		base, end := 0, len(types)
		if i == 0 && (!physical || stream) {
			base = p.rels[physicalRelOrdinal(p, 0)].offset
		}
		if eager && i+1 < len(chain.steps) {
			end = p.rels[inner].offset + p.rels[inner].colCount
		}
		x := db.bindLoopStep(p, env, types[:end], base, inner, indices, eager)
		if x == nil {
			return nil
		}
		chain.steps[i] = x
	}
	// Staged joins finish one edge before starting the next. Streaming
	// joins extend the same prefix in place, one row at a time. One
	// match window suffices for either, once all steps are eligible.
	last := chain.steps[len(chain.steps)-1]
	chain.storage = takeColumnBuffers()
	if !last.initMatchBlock(types, chain.storage) {
		chain.storage.release()
		return nil
	}
	for _, x := range chain.steps {
		if x.dst.spool != nil {
			// A point has no pending siblings. A terminal or staged
			// probe consumes whole blocks. Only a streaming parent
			// with fanout must preserve a separate first block.
			if x.pk != nil || x == last || !stream {
				r := &p.rels[x.inner]
				x.dst.first = last.input.columns[r.offset : r.offset+r.colCount]
			}
			if !x.dst.initColumns(chain.storage) {
				chain.storage.release()
				return nil
			}
		}
		if x == last {
			break
		}
		end := len(types)
		if eager {
			end = p.rels[x.inner].offset + p.rels[x.inner].colCount
		}
		x.input.columns = last.input.columns[:end]
		x.payload = last.payload
		for len(x.payload) > 0 && x.payload[len(x.payload)-1] >= end {
			x.payload = x.payload[:len(x.payload)-1]
		}
	}
	return chain
}

func (c *typedJoinChain) start(position int, out *rowSpool) {
	reader := c.reader
	if position+1 < len(c.steps) {
		reader = &typedReader{}
	}
	x := c.steps[position]
	x.out = out
	out.startTyped(reader, c.types[:len(x.input.columns)])
	// The final reader can escape into a projection or materialized CTE.
	if reader != c.reader {
		reader.source.storage = c.storage
	}
}

func (c *typedJoinChain) runEager(inputs []*rowSpool, work []int64, m *costMeter) error {
	left := inputs[physicalRelOrdinal(c.reader.plan, 0)]
	for i, x := range c.steps {
		c.start(i, &rowSpool{})
		if err := x.runStep(i, left, inputs[x.inner], work, m); err != nil {
			return err
		}
		left = x.out
	}
	// All static inner relations remain charged through the final step.
	for _, input := range inputs {
		input.close()
	}
	return nil
}

// Padding adds NULL slots and preserves each driver's actual payload.
func (r *typedReader) placementBytes(width int) int64 {
	return r.retained + int64(r.count)*int64(width-len(r.source.types))*memoryValue
}

// Borrow the driver's columns, admitting the ordinary full-width
// placement spool before releasing the narrower source. Future slots
// are NULL even when their relation is physically before the driver.
func (c *typedJoinChain) place(driver, dst *rowSpool, offset int) bool {
	r := driver.native
	if r == nil {
		return false
	}
	prefix := &typedRelation{types: c.types, n: r.source.n}
	placed := &typedReader{source: prefix, count: r.count, retained: r.placementBytes(len(c.types))}
	if !dst.keepTyped(placed) {
		return false
	}
	prefix.blocks = make([]typedBlock, len(r.source.blocks))
	for k, b := range r.source.blocks {
		cols := make([]batchColumn, len(c.types))
		for j := range cols {
			for i := range cols[j].nulls {
				cols[j].nulls[i] = 0xff
			}
		}
		copy(cols[offset:], b.columns)
		prefix.blocks[k] = typedBlock{columns: cols, rows: b.rows}
	}
	return true
}

func (c *typedJoinChain) step(position int, left, right *rowSpool, work []int64, m *costMeter, own *blockingOwner) (*rowSpool, error) {
	x := c.steps[position]
	if left.native == nil || right.native == nil && x.dst.spool == nil {
		return nil, nil
	}
	p := x.plan
	if hash := p.phys.joinSteps[position].hashJoin; hash != nil {
		step := typedHashStep{left: left, right: right, prefix: true, ro: p.rels[x.inner].offset, hash: hash, onIndices: x.onIndices}
		out, err := own.db.joinTyped(p, step, x.env, m, own, position)
		if out != nil {
			if out.hasPrefix() && position+1 == len(c.steps) {
				if err := out.finishPrefix(p, m); err != nil {
					return nil, err
				}
			}
			own.db.paths.join(true, false, left.count)
			own.db.explainActual.joinStep(p, position, true, out.count, m.Accrued, work)
		}
		return out, err
	}
	c.start(position, own.spool())
	return x.out, x.runStep(position, left, right, work, m)
}

// The indexed chain keeps one live probe per depth. Finish a child's
// complete probe before testing its parent's next candidate so memory,
// ON work and cancellation follow the same depth-first order.
func (c *typedJoinChain) indexed(driver, out *rowSpool, work []int64, m *costMeter) (*rowSpool, error) {
	start := m.Accrued
	c.start(len(c.steps)-1, out)
	for i, x := range c.steps {
		x.out = out
		if i+1 < len(c.steps) {
			x.child = c.steps[i+1]
		}
	}
	root := c.steps[0]
	for k := range driver.native.source.blocks {
		// A whole block of NULL keys or misses can skip every ON poll.
		if err := m.Poll(); err != nil {
			return nil, err
		}
		b := &driver.native.source.blocks[k]
		for i := range b.rows {
			if err := root.descend(b, i, m); err != nil {
				return nil, err
			}
		}
	}
	driver.close()
	db := root.env.exec
	for i, x := range c.steps {
		work[x.inner] = x.scanCost
		db.paths.join(false, true, x.probes)
		db.paths.add("join/typed", x.kept, 0, -1)
		if profile := db.explainActual; profile != nil {
			profile.join(false, x.kept)
			start = saturatingCostAdd(start, x.scanCost)
			start = saturatingCostAdd(start, x.onCost)
			if i+1 < len(c.steps) {
				profile.recordMeter("Nested Loop", start)
			}
		}
	}
	return out, nil
}

func (x *typedLoop) descend(left *typedBlock, at int, m *costMeter) error {
	start := m.Accrued
	x.probes++
	defer x.dst.spool.close()
	if err := x.seek(left, at, m); err != nil {
		return err
	}
	x.scanCost += m.Accrued - start
	return x.probe(left, at, x.dst.spool, m)
}
