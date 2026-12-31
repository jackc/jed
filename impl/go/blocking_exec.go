package jed

// Blocking operators retain the eager executor's logical phases while moving
// their input, keyed state and output through bounded scratch owners. Existing
// gather/window operators remain separate owners; spilling their downstream
// aggregate or join state does not claim a whole-query memory limit.
//
// Every spill structure charges its resident elements to the statement's query-memory account
// (memory.md §6.6) and returns them on spill or when discarded. Go has no destructors, so each
// structure is released (or closed) explicitly at the point it is discarded — the same points, in
// the same order relative to the lane's reservations, as the Rust core's scope ends — and the lane's
// owner closes whatever is left (scratch files included) when the lane returns.

import (
	"bytes"
	"errors"
	"slices"
)

func (db *engine) boundedBlockingEligible(p *selectPlan) bool {
	if db.spill == nil || db.session.workMem == 0 {
		return db.residentConditionalJoin(p)
	}
	if len(p.rels) == 0 && !p.isAgg && !p.distinct && p.distinctOn == 0 {
		return false
	}
	// An order-only walk also drops adjacent DISTINCT ON duplicates as it reads.
	if streamingScanEligible(p) || p.phys.indexOrder != nil {
		return false
	}
	if len(p.rels) == 1 && !p.isAgg && !p.distinct && p.distinctOn == 0 {
		return false
	}
	// A join takes the bounded lane only when it hashes or is a multi-step physical join — the same
	// predicate as the Rust core's blocking_spill_eligible. The lane choice must be mirrored across
	// cores because a lane determines which rows are query-memory row buffers (memory.md §5.4).
	return p.isAgg || p.distinct || p.distinctOn > 0 || p.phys.hashJoin != nil || len(p.phys.joinSteps) > 0
}

// blockingOwner owns the lane's scratch structures, so an error path never leaks a scratch file or a
// query-memory charge: whatever is still open when the lane returns is closed, except the output
// spool that escapes into the emitter.
type blockingOwner struct {
	db          *engine
	projectJoin bool // output goes to another typed reader or CTE
	chain       *typedJoinChain
	spools      []*rowSpool
	maps        []*stateMap
	tables      []*hashRows
}

func (o *blockingOwner) spool() *rowSpool {
	s := newRowSpool(o.db)
	o.spools = append(o.spools, s)
	return s
}

func (o *blockingOwner) adopt(s *rowSpool) *rowSpool {
	o.spools = append(o.spools, s)
	return s
}

func (o *blockingOwner) stateMap() *stateMap {
	m := newStateMap(o.db)
	o.maps = append(o.maps, m)
	return m
}

func (o *blockingOwner) hashRows() *hashRows {
	h := newHashRows(o.db)
	o.tables = append(o.tables, h)
	return h
}

func (o *blockingOwner) closeAll(escaped *rowSpool) {
	for _, s := range o.spools {
		if s != escaped {
			s.close()
		}
	}
	for _, m := range o.maps {
		m.close()
	}
	for _, h := range o.tables {
		h.close()
	}
}

// spoolMaterialized spools a materialized relation's rows: they leave the Q1 row account and enter
// spool residency with their untouched slots NULLed (memory.md §5.3/§6.1). The caller owns (and
// closes) the returned spool.
func (db *engine) spoolMaterialized(rows []storedRow, mask []bool, m *costMeter) (*rowSpool, error) {
	releaseRowsMasked(m, rows, mask)
	spool := newRowSpool(db)
	// materializeRel owns the outer slice, even for a shared CTE. Reuse
	// its headers unless a filtered suffix could keep discarded rows alive.
	// Leave the first overflowing row to push so it spills the prefix.
	if !m.queryMemoryActive() && len(rows) == cap(rows) {
		for i, row := range rows {
			row = topKPruneUntouched(row, mask)
			size := rowBytes(row)
			if size > spool.budget-spool.bytes {
				break
			}
			rows[i] = row
			spool.bytes += size
			spool.count++
		}
		spool.rows, rows = rows[:spool.count], rows[spool.count:]
	}
	for _, row := range rows {
		if err := spool.push(topKPruneUntouched(row, mask)); err != nil {
			spool.close()
			return nil, err
		}
	}
	return spool, nil
}

// A row spool with no predicate already holds the filtered stream.
// Keep the separate pass when its admissions or polls are observable.
func blockingFilter(rows *rowSpool, p *selectPlan, env *evalEnv, m *costMeter, own *blockingOwner) (*rowSpool, error) {
	if rows.native == nil && p.postJoinFilter() == nil && !m.queryMemoryActive() && m.cancel == nil {
		return rows, rows.flush()
	}
	filtered := own.spool()
	var err error
	if r := rows.native; r != nil {
		if membershipInput(p) != nil {
			// A membership hash is built only once. On spill transfer
			// selected positions, never rerun the probes.
			if err := r.selectRows(m); err != nil {
				return nil, err
			}
			r.retained = r.source.measure(nil, r.selected)
			if !filtered.keepTyped(r) {
				own.db.paths.add("fallback/filter", int64(r.count), 0, 0)
				err = r.each(filtered.push)
			}
			rows.close()
			return filtered, err
		} else if !m.queryMemoryActive() {
			if err := r.selectRows(m); err != nil {
				return nil, err
			}
			r.releaseRejected(m)
			filtered.keepTyped(r)
		} else if own.projectJoin || directDistinct(p) || r.countKey != nil || p.isAgg && meteredAggregateInput(p, &env.ctes) {
			if err := r.filterSpool(filtered, m); err != nil {
				return nil, err
			}
		}
	}
	if p.postJoinFilter() != nil && filtered.native == nil {
		own.db.paths.add("filter/row", rows.count, 0, 0)
	}
	if filtered.native == nil {
		err = rows.each(func(row storedRow) error {
			if err := m.PollStep(); err != nil {
				return err
			}
			if p.postJoinFilter() != nil {
				v, err := p.postJoinFilter().evalFilter(row, env, m)
				if err != nil {
					return err
				}
				if !v {
					return nil
				}
			}
			return filtered.push(row)
		})
	}
	if err != nil {
		return nil, err
	}
	rows.close()
	return filtered, nil
}

func (db *engine) scanBlockingRel(p *selectPlan, i int, env *evalEnv, m *costMeter, own *blockingOwner) (*rowSpool, error) {
	r := p.rels[i]
	typedJoin := own.chain != nil || db.typedJoinEligible(p, m)
	projectedJoin := (r.derived != nil || r.cte != nil) && typedJoin && !p.whereContradiction() &&
		len(env.outer) == 0 && (r.cte == nil || len(env.ctes.outers[*r.cte]) == 0)
	if projectedJoin || (p.isAgg || p.distinct) && len(p.rels) == 1 && (r.cte != nil || r.derived != nil) {
		var input *typedReader
		var err error
		if projectedJoin {
			input, err = db.readTypedInput(p, i, env, m)
		} else {
			input, err = db.readTyped(p, env, m)
		}
		if err != nil {
			return nil, err
		}
		if input != nil {
			out := own.spool()
			m.releaseQuery(input.retained)
			if out.keepTyped(input) {
				// A metered WHERE pass or key decoration can expand rows. Keep
				// exactly the payloads charged to this reference's spool.
				if projectedJoin || m.queryMemoryActive() || len(p.groupExprs) != 0 {
					input.source = input.source.maskedView(p.relMasks[i])
				}
				if projectedJoin && own.chain != nil {
					input.compactJoinInput()
				}
				if projectedJoin && r.cte != nil {
					db.laneTools().typed.joinCTEInputs++
				}
				return out, nil
			}
			db.laneTools().typed.declinedBudget++
			// The ordinary spool chooses the precise row that spills.
			err = input.each(func(row storedRow) error { return out.push(topKPruneUntouched(row, p.relMasks[i])) })
			return out, err
		}
	}
	if sb := p.phys.relBounds[i]; len(p.rels) > 1 && sb != nil && sb.index != nil && sb.index.endpoint == nil && !p.whereContradiction() {
		out := own.spool()
		if typedJoin && r.colCount <= maxTypedSlots {
			store := db.lkpStoreScoped(r.db, r.tableName)
			slots := make([]colType, r.colCount)
			var dst indexColumns
			var storage *columnBuffers
			if own.chain != nil {
				storage = own.chain.storage
			}
			if bindJoinSlots(slots, store.colTypes, p.relMasks[i]) && dst.bind(p, i, env, slots, out, &typedReader{}) && dst.initColumns(storage) {
				err := db.gatherIndex(p, i, sb.index, nil, env, m, nil, out.push, &dst)
				db.explainActual.scan(i, out.count, out.count)
				return out, err
			}
		}
		return out, db.gatherJoinSpool(p, i, sb.index, nil, env, m, out)
	}
	if ib := p.aggregateRange(); ib != nil {
		out, err := db.typedIndexRange(p, ib, env, m)
		if err != nil {
			return nil, err
		}
		if out != nil {
			return own.adopt(out), nil
		}
	}
	if r.srf != nil || r.cte != nil || r.derived != nil || p.phys.relBounds[i].needsEagerScan() {
		// Those producers retain their existing upstream materialization contract. Transfer their
		// owned rows into bounded downstream state instead of disabling spill entirely.
		rows, err := db.materializeRel(p, i, env.params, env.outer, nil, env.rng, env.ctes, m)
		if err != nil {
			return nil, err
		}
		// Spool residency is operator state bounded by work_mem (memory.md §6.6): the rows leave the
		// query-memory row account as they enter the spool.
		spool, err := db.spoolMaterialized(rows, p.relMasks[i], m)
		if err != nil {
			return nil, err
		}
		return own.adopt(spool), nil
	}
	return db.scanBlockingBase(p, i, env, m, own.spool(), false, own.chain != nil)
}

// An eager memory scan may borrow this collector only if it can keep
// typed blocks. Decline before opening the bound or charging the scan.
func (db *engine) scanBlockingBase(p *selectPlan, i int, env *evalEnv, m *costMeter, out *rowSpool, requireTyped, chain bool) (*rowSpool, error) {
	r := p.rels[i]
	store := db.lkpStoreScoped(r.db, r.tableName)
	mask := p.relMasks[i]
	_, pushed := p.pushedFilter(i)
	leaf := db.typedBlockingScan(p, store, mask, env, m, out, pushed, chain)
	if requireTyped && out.native == nil {
		return nil, nil
	}
	b := unboundedBound()
	empty := false
	if sb := p.phys.relBounds[i]; sb != nil && sb.pk != nil {
		b, empty = db.buildKeyBound(sb.pk, env.params, env.outer, nil)
	}
	if empty {
		db.explainActual.scan(i, 0, 0)
		return out, nil
	}
	pages, slabs, err := store.OverlapScanUnits(b, p.relMasks[i])
	if err != nil {
		return nil, err
	}
	m.Charge(costs.PageRead*int64(pages) + costs.ValueDecompress*int64(slabs) + costs.IndexFetch*int64(store.pointFetches(b)))
	// Walk the bound reading only the touched columns, each resolved straight from its leaf (the
	// columnar lanes' walk, packed-leaf.md §11 Track A5): an untouched column is not a SQL input to
	// this plan, so it is never reconstructed and enters the spool as NULL. The scan block was charged
	// above from the same bound and mask.
	textColumn := -1
	if out.native != nil && pushed == nil {
		textColumn = out.native.source.soleTextColumn(mask)
	}
	var scratch storedRow
	coverage := db.paths.newLeafCoverage()
	leaf = coverage.measure(leaf, "scan/column")
	read, _, err := store.rows.foldScanWithLeaf(b, store.scanSrc(), leaf, func(n *pnode, ri int) error {
		if err := m.Step(); err != nil {
			return err
		}
		m.Charge(costs.StorageRowRead)
		if textColumn >= 0 && out.native != nil {
			u, err := n.largeTextAt(ri, textColumn)
			if err != nil {
				return err
			}
			if u != nil {
				return out.pushLargeText(textColumn, u, m)
			}
		}
		row, err := store.readMasked(n, ri, mask, scratch)
		if err != nil {
			return err
		}
		scratch = row
		// The relation's pushed WHERE conjuncts (planner.md §3.2), exactly as materializeRel runs them.
		if pushed != nil {
			v, err := pushed.evalFilter(row, env, m)
			if err != nil {
				return err
			}
			if !v {
				return nil
			}
		}
		if out.native != nil {
			if (out.spill == nil || out.budget == 0) && m.queryMemoryActive() {
				if err := out.charge.reserve(m, memRowBytesMasked(row, mask)); err != nil {
					return err
				}
			}
			if ok, err := out.admitTyped(memRowBytes(row)); err != nil {
				return err
			} else if ok {
				out.native.source.appendRow(row)
				return nil
			}
		}
		scratch = nil // the spool keeps the row
		return out.push(row)
	})
	if err != nil {
		return nil, err
	}
	coverage.publish(db.paths)
	db.paths.remainder(coverage, read, "scan/row", "fallback/scan", true)
	db.explainActual.scan(i, int64(read), out.count)
	return out, nil
}

func joinKeyParts(p *hashJoinPlan, offset int, build bool) ([]int, []dataType) {
	indices := make([]int, len(p.keys))
	types := make([]dataType, len(p.keys))
	for i, k := range p.keys {
		indices[i] = k.left - offset
		if build {
			indices[i] = k.right - offset
		}
		types[i] = k.ty
	}
	return indices, types
}

// spillHashTable is the bounded lane's hash-join build side: each build row whose key has no NULL is
// a hashRows entry [key bytes, row] under the key's full hash, so a probe walks one hash's rows in
// build order and rechecks the full key.
type spillHashTable struct {
	db          *engine
	entries     *hashRows
	leftIndices []int
	types       []dataType
}

func (db *engine) buildSpillHashTable(hash *hashJoinPlan, buildOffset, probeOffset int, rows *rowSpool, m *costMeter, own *blockingOwner) (*spillHashTable, error) {
	leftIndices, types := joinKeyParts(hash, probeOffset, false)
	rightIndices, _ := joinKeyParts(hash, buildOffset, true)
	t := &spillHashTable{db: db, entries: own.hashRows(), leftIndices: leftIndices, types: types}
	err := rows.each(func(row storedRow) error {
		if err := m.PollStep(); err != nil {
			return err
		}
		return t.add(row, rightIndices, m)
	})
	if err != nil {
		return nil, err
	}
	return t, nil
}

// The table takes ownership of row. Keep duplicates in build order even
// when a consumer will stop after the first qualifying match.
func (t *spillHashTable) add(row storedRow, indices []int, m *costMeter) error {
	key, present, err := hashJoinRowKey(row, indices, t.types, costs.HashBuild, m)
	if err != nil || !present {
		return err
	}
	return t.entries.push(hashJoinFNV1a(key), storedRow{ByteaValue(key), CompositeValue(row)})
}

// close discards the table (the step completed).
func (t *spillHashTable) close() {
	if t != nil {
		t.entries.close()
	}
}

// probe collects the build rows matching left's key into a spool the caller owns (and closes). The
// probe charges every collision check before the caller evaluates ON.
func (t *spillHashTable) probe(left storedRow, m *costMeter) (*rowSpool, error) {
	matches := newRowSpool(t.db)
	if err := t.eachMatch(left, m, matches.push); err != nil {
		matches.close()
		return nil, err
	}
	return matches, nil
}

// Ordinary joins collect all matches. EXISTS can test their residual
// one at a time without ever materializing an entire probe's fan-out.
func (t *spillHashTable) eachMatch(left storedRow, m *costMeter, visit func(storedRow) error) error {
	key, present, err := hashJoinRowKey(left, t.leftIndices, t.types, costs.HashProbe, m)
	if err != nil || !present {
		return err
	}
	return t.entries.each(hashJoinFNV1a(key), func(entry storedRow) error {
		stored := []byte(entry[0].str())
		if err := m.Step(); err != nil {
			return err
		}
		m.Charge(costs.HashProbe * hashJoinWork(int64(min(len(stored), len(key)))))
		if bytes.Equal(stored, key) {
			return visit(*entry[1].composite())
		}
		return nil
	})
}

// execBoundedBlocking is the bounded-spill lane. Its spill structures reserve without the meter in
// reach, so a rejected reservation is passed through costFirst here (memory.md §6.7).
func (db *engine) execBoundedBlocking(p *selectPlan, env *evalEnv, m *costMeter, projectJoin bool) (emitter, error) {
	em, err := db.execBoundedBlockingLane(p, env, m, projectJoin)
	if err != nil {
		return emitter{}, m.costFirst(err)
	}
	return em, nil
}

// blockingHaving is the bounded-spill lane's HAVING stage: each group row, in order, is kept in a new
// spool when the predicate is TRUE; the consumed spool is discarded once the pass completes. The
// columnar aggregate lane's bounded form runs it over its own output spool (memory.md §6.6.1).
func (db *engine) blockingHaving(p *selectPlan, rows *rowSpool, env *evalEnv, m *costMeter, own *blockingOwner) (*rowSpool, error) {
	kept := own.spool()
	err := rows.each(func(row storedRow) error {
		if err := m.PollStep(); err != nil {
			return err
		}
		v, err := p.having.evalFilter(row, env, m)
		if err != nil {
			return err
		}
		if v {
			return kept.push(row)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	rows.close()
	return kept, nil
}

func (db *engine) execBoundedBlockingLane(p *selectPlan, env *evalEnv, m *costMeter, projectJoin bool) (emitter, error) {
	if len(p.rels) >= 3 && (len(p.phys.relationOrder) != len(p.rels) || len(p.phys.joinSteps)+1 != len(p.rels)) {
		copyPlan := *p
		p = &copyPlan
		p.phys.relationOrder = make([]int, len(p.rels))
		for i := range p.rels {
			p.phys.relationOrder[i] = i
		}
		p.phys.joinSteps = make([]physicalJoinStep, len(p.joins))
		for i := range p.joins {
			p.phys.joinSteps[i] = physicalJoinStep{onIndices: []int{i}}
			if i == 0 {
				p.phys.joinSteps[i].hashJoin = p.phys.hashJoin
			}
		}
	}
	own := &blockingOwner{db: db, projectJoin: projectJoin}
	var escaped *rowSpool
	defer func() { own.closeAll(escaped) }()

	if p.phys.joinPkOrdered {
		out, err := db.boundedJoinTopN(p, own, env, m)
		if err != nil {
			return emitter{}, err
		}
		count := out.count
		stream, err := out.output()
		if err != nil {
			return emitter{}, err
		}
		escaped = out
		return emitter{sorted: stream, mode: emitSorted, end: count, identity: true, precharged: true}, nil
	}

	root := selectActualRootNode(p)
	rows, err := db.tryGroupedJoin(p, env, m)
	if err != nil {
		return emitter{}, err
	}
	if rows != nil {
		db.paths.add("join/aggregate", -1, -1, -1)
		own.adopt(rows)
	} else {
		n := len(p.rels)
		own.chain = db.bindJoinChain(p, env, m, projectJoin, false)
		if own.chain != nil {
			defer own.chain.storage.release()
		}
		inputs := make([]*rowSpool, n)
		work := make([]int64, n)
		for i := 0; i < n; i++ {
			before := m.Accrued
			if p.rels[i].lateral || p.phys.relINLBounds[i] != nil {
				inputs[i] = own.spool()
			} else {
				s, err := db.scanBlockingRel(p, i, env, m, own)
				if err != nil {
					return emitter{}, err
				}
				inputs[i] = s
			}
			work[i] = m.Accrued - before
		}
		switch {
		case n >= 2:
			var err error
			if rows, err = db.blockingJoinSteps(p, inputs, env, work, n-1, m, own); err != nil {
				return emitter{}, err
			}
		case n == 0:
			rows = own.spool()
			if err := rows.push(storedRow{}); err != nil {
				return emitter{}, err
			}
		default:
			rows = inputs[0]
		}
		order := make([]int, n)
		for i := range order {
			order[i] = i
		}
		if len(p.phys.relationOrder) == n {
			copy(order, p.phys.relationOrder)
		}
		for _, i := range order {
			node := selectActualRelNode(p.rels[i])
			if root != node {
				db.explainActual.record(node, work[i])
			}
		}
		if n >= 2 {
			node := "Nested Loop"
			if n == 2 && p.phys.hashJoin != nil || n > 2 && p.phys.joinSteps[len(p.phys.joinSteps)-1].hashJoin != nil {
				node = "Hash Join"
			}
			if root != node {
				db.explainActual.recordMeter(node, m.Accrued)
			}
		}
		if rows.pairs != nil {
			switch {
			case !rows.pairsFit(p.postJoinFilter(), m):
				db.paths.add("fallback/join", int64(len(rows.pairs.pairs)), 0, 0)
				if err := rows.expandPairs(); err != nil {
					return emitter{}, err
				}
			case rows.pairs.aggregate != nil:
				if err := rows.gatherAggregate(m); err != nil {
					return emitter{}, err
				}
				db.laneTools().typed.joinAggregate++
			default:
				return rows.orderedPairs(p, env, m)
			}
		}
		rows, err = blockingFilter(rows, p, env, m, own)
		if err != nil {
			return emitter{}, err
		}
		if p.postJoinFilter() != nil {
			db.explainActual.output("Filter", rows.count)
		}
		if p.postJoinFilter() != nil && root != "Filter" {
			db.explainActual.recordMeter("Filter", m.Accrued)
		}
		if own.projectJoin && rows.native != nil {
			// The projection retains the input spool's charge until the
			// last output has been admitted, just like the sorted stream.
			rows.charge = nil
			return rows.native.project(), nil
		}
		if p.hasWindow && !p.isAgg {
			if rows, err = db.blockingWindow(p, rows, env, m, own); err != nil {
				return emitter{}, err
			}
		}
		if p.isAgg {
			var grouped *rowSpool
			if rows.native != nil && len(p.groupKeys) > 0 {
				result, ok, err := rows.native.groupRows(m, true)
				if err != nil {
					return emitter{}, err
				}
				if ok {
					rows.native.recordGroupPaths(rows.count)
					if result.reader != nil {
						rows.close()
						return result.emit(p, env, m, own, &escaped)
					}
					grouped, err = result.toSpool(own)
					if err != nil {
						return emitter{}, err
					}
					rows.close()
				}
			}
			if grouped == nil {
				grouped, err = db.blockingAggregate(p, rows, env, m, own)
				if err != nil {
					return emitter{}, err
				}
			}
			rows = grouped
		}
	}
	if p.isAgg {
		if p.having != nil {
			if rows, err = db.blockingHaving(p, rows, env, m, own); err != nil {
				return emitter{}, err
			}
		}
		db.explainActual.output("Aggregate", rows.count)
		if root != "Aggregate" {
			db.explainActual.recordMeter("Aggregate", m.Accrued)
		}
		if p.hasWindow {
			if rows, err = db.blockingWindow(p, rows, env, m, own); err != nil {
				return emitter{}, err
			}
		}
	}
	if rows.native != nil && directDistinct(p) {
		em, err := rows.native.distinct(m, true)
		if err != errDistinctSpill {
			return em, err
		}
	}
	distinctOrder := p.projectedDistinctOrder()
	earlySort := int64(-1)
	if len(p.order) > 0 && distinctOrder == nil && !(p.hasWindow && p.phys.pkOrdered) {
		before := m.Accrued
		if rows, err = db.blockingOrder(p, rows, env, m, own); err != nil {
			return emitter{}, err
		}
		earlySort = db.explainActual.sorted(p, before, m.Accrued)
	}
	if p.distinctOn > 0 {
		// DISTINCT ON (grammar.md §11.1): the sorted spool keeps the first row of each run of equal
		// dedup keys. Only the previous survivor's key values are held.
		keys := p.order[:p.distinctOn]
		kept := own.spool()
		var prev []Value
		err := rows.each(func(row storedRow) error {
			if err := m.PollStep(); err != nil {
				return err
			}
			if prev != nil {
				same := true
				for i, k := range keys {
					if keyCmp(prev[i], row[k.idx], k.descending, k.nullsFirst) != 0 {
						same = false
						break
					}
				}
				if same {
					return nil
				}
			}
			prev = make([]Value, len(keys))
			for i, k := range keys {
				prev[i] = row[k.idx]
			}
			return kept.push(row)
		})
		if err != nil {
			return emitter{}, err
		}
		rows.close()
		rows = kept
		db.explainActual.output("Distinct", rows.count)
		if root != "Distinct" {
			db.explainActual.recordMeter("Distinct", m.Accrued)
		}
	}
	if p.distinct {
		seen := own.stateMap()
		distinct := own.spool()
		err := rows.each(func(row storedRow) error {
			if err := m.PollStep(); err != nil {
				return err
			}
			out := make(storedRow, len(p.projections))
			for i, e := range p.projections {
				v, err := e.eval(row, env, m)
				if err != nil {
					return err
				}
				out[i] = v
			}
			if err := chargeHashKeys(m, out); err != nil {
				return err
			}
			inserted, err := seen.insert(out)
			if err != nil || !inserted {
				return err
			}
			m.Charge(costs.StateEntry)
			return distinct.push(out)
		})
		if err != nil {
			return emitter{}, err
		}
		// The DISTINCT pass completed: its input and its dedup set are discarded.
		rows.close()
		seen.close()
		rows = distinct
		db.explainActual.plainDistinct(p, rows.count, m.Accrued, earlySort)
		if distinctOrder != nil {
			chargeOrderInput(m, p, rows.count)
			rows, err = db.blockingDistinctOrder(rows, distinctOrder, m, own)
			if err != nil {
				return emitter{}, err
			}
			if root != "Sort" {
				db.explainActual.recordMeter("Sort", m.Accrued)
			}
		}
	}
	total := rows.count
	start := int64(0)
	if p.offset != nil {
		start = min(*p.offset, total)
	}
	count := total - start
	if p.limit != nil {
		count = min(count, *p.limit)
	}
	sorted, err := rows.output()
	if err != nil {
		return emitter{}, err
	}
	escaped = rows
	for i := int64(0); i < start; i++ {
		if _, _, err := sorted.next(); err != nil {
			sorted.close()
			return emitter{}, err
		}
	}
	return emitter{sorted: sorted, mode: emitSorted, end: count, identity: p.distinct}, nil
}

// blockingOrder evaluates every ORDER BY expression before any collation decoration can fail, then
// sorts through the external sorter (each row carrying one key per ORDER BY slot) and spools the
// sorted rows; the sorter's final run is discarded once the spool is filled.
func (db *engine) blockingOrder(p *selectPlan, rows *rowSpool, env *evalEnv, m *costMeter, own *blockingOwner) (*rowSpool, error) {
	chargeOrderInput(m, p, rows.count)
	// Each pass consumes one row before writing one. Reuse resident
	// headers behind the read position. A spilled input has no headers
	// to borrow. Each new owner still admits and spills its own rows.
	decorated := own.spool()
	decorated.rows = rows.rows[:0]
	err := rows.each(func(row storedRow) error {
		return decorated.pushOrderRow(p, row, env, m)
	})
	if err != nil {
		return nil, err
	}
	rows.close()
	return db.sortDecorated(p, decorated, m, own)
}

func (decorated *rowSpool) pushOrderRow(p *selectPlan, row storedRow, env *evalEnv, m *costMeter) error {
	if err := m.PollStep(); err != nil {
		return err
	}
	if len(p.orderExprs) > 0 {
		dst := make(storedRow, len(row), len(row)+len(p.orderExprs))
		copy(dst, row)
		row = dst
	}
	for _, e := range p.orderExprs {
		v, err := e.eval(row, env, m)
		if err != nil {
			return err
		}
		row = append(row, v)
	}
	return decorated.push(row)
}

// Both ordinary rows and a typed group sort that outgrew its budget
// arrive with the ORDER BY expressions appended in plan order.
func (db *engine) sortDecorated(p *selectPlan, decorated *rowSpool, m *costMeter, own *blockingOwner) (*rowSpool, error) {
	var s *sorter
	defer func() {
		if s != nil {
			s.close()
		}
	}()
	err := decorated.each(func(row storedRow) error {
		dst := make(storedRow, len(row), len(row)+len(p.order))
		copy(dst, row)
		for _, k := range p.order {
			key := row[k.idx]
			if err := chargeSortKey(m, key, k.collation); err != nil {
				return err
			}
			if k.collation != nil && (key.kind == ValText || key.kind == ValBpchar || key.kind == ValArray) {
				b, err := collationSortKey(k.collation, key)
				if err != nil {
					return err
				}
				key = ByteaValue(b)
			}
			dst = append(dst, key)
		}
		if s == nil {
			keys := make([]orderSlot, len(p.order))
			for i, k := range p.order {
				keys[i] = orderSlot{idx: len(row) + i, descending: k.descending, nullsFirst: k.nullsFirst}
			}
			s = db.newSorterFor(keys)
			s.buf = decorated.rows[:0]
		}
		return s.push(dst)
	})
	if err != nil {
		return nil, err
	}
	decorated.close()
	if s == nil {
		s = db.newSorterFor(nil)
	}
	return sortedSpool(s, own)
}

// The projected tuple already contains every sort key (memory.md §6.6).
func (db *engine) blockingDistinctOrder(rows *rowSpool, order []orderSlot, m *costMeter, own *blockingOwner) (*rowSpool, error) {
	s := db.newSorterFor(order)
	defer s.close()
	if err := rows.each(func(row storedRow) error {
		if err := m.PollStep(); err != nil {
			return err
		}
		if err := chargeSortKeys(m, row, order); err != nil {
			return err
		}
		return s.push(row)
	}); err != nil {
		return nil, err
	}
	rows.close()
	return sortedSpool(s, own)
}

func sortedSpool(s *sorter, own *blockingOwner) (*rowSpool, error) {
	sorted, err := s.finish()
	if err != nil {
		return nil, err
	}
	defer sorted.close()
	out := own.spool()
	out.rows = sorted.mem[:0]
	for {
		row, ok, err := sorted.next()
		if err != nil {
			return nil, err
		}
		if !ok {
			break
		}
		if err := out.push(row); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// blockingWindow runs the window stage. Its input is materialized as a query-memory row buffer
// (memory.md §5.1) — pre-projection rows under the touched mask, or projected-shape group rows for a
// grouped window — while the window runs; the consumed input spool is discarded once the output
// spool is filled.
func (db *engine) blockingWindow(p *selectPlan, rows *rowSpool, env *evalEnv, m *costMeter, own *blockingOwner) (*rowSpool, error) {
	var mask []bool
	if !p.isAgg {
		mask = p.memoryMask(m)
	}
	// The window is the only remaining reader. Reuse the resident
	// headers for the window buffer, then for the extended output.
	rs := rows.rows[:0]
	if err := rows.each(func(r storedRow) error {
		if err := m.admitRowMasked(r, mask); err != nil {
			return err
		}
		rs = append(rs, r)
		return nil
	}); err != nil {
		return nil, err
	}
	if err := applyWindowStage(rs, p.windowSpecs, p.windowKeys, env, m); err != nil {
		return nil, err
	}
	if p.phys.pkReverse {
		slices.Reverse(rs)
	}
	releaseRowsMasked(m, rs, mask)
	out := own.spool()
	out.rows = rows.rows[:0]
	for _, r := range rs {
		if err := out.push(r); err != nil {
			return nil, err
		}
	}
	if selectActualRootNode(p) != "Window" {
		db.explainActual.recordMeter("Window", m.Accrued)
	}
	rows.close()
	return out, nil
}

// An indexed join input streams directly into its spillable spool. This
// accounts for each resident row once, even on a skewed inner probe.
func (db *engine) gatherJoinSpool(p *selectPlan, ri int, ib *indexBoundPlan, left storedRow, env *evalEnv, m *costMeter, out *rowSpool) error {
	if err := db.gatherIndexRows(p, ri, ib, left, env, m, nil, out.push); err != nil {
		return err
	}
	db.explainActual.scan(ri, out.count, out.count)
	return nil
}

// blockingDynamicRight re-materializes a LATERAL / index-nested-loop inner relation for one left row
// and spools it; the caller closes the spool once that left row's join work is done.
func (db *engine) blockingDynamicRight(p *selectPlan, inner int, left storedRow, env *evalEnv, m *costMeter, work []int64) (*rowSpool, error) {
	outer := env.outer
	boundLeft := left
	if p.rels[inner].lateral {
		outer = append(append([]storedRow(nil), outer...), left)
		boundLeft = nil
	}
	before := m.Accrued
	if sb := p.phys.relINLBounds[inner]; sb != nil && sb.index != nil && sb.index.endpoint == nil && !p.rels[inner].lateral && !p.whereContradiction() {
		out := newRowSpool(db)
		err := db.gatherJoinSpool(p, inner, sb.index, left, env, m, out)
		work[inner] += m.Accrued - before
		if err != nil {
			out.close()
			return nil, err
		}
		return out, nil
	}
	rows, err := db.materializeRel(p, inner, env.params, outer, boundLeft, env.rng, env.ctes, m)
	work[inner] += m.Accrued - before
	if err != nil {
		return nil, err
	}
	return db.spoolMaterialized(rows, p.relMasks[inner], m)
}

// blockingStepKinds reports whether a join step emits unmatched left and/or right rows.
func blockingStepKinds(p *selectPlan, onIndices []int) (emitLeft, emitRight bool) {
	for _, i := range onIndices {
		switch p.joins[i].kind {
		case joinLeft:
			emitLeft = true
		case joinRight:
			emitRight = true
		case joinFull:
			emitLeft, emitRight = true, true
		}
	}
	return emitLeft, emitRight
}

// blockingJoinSteps places the driver's rows into the full-width layout, then runs count join steps
// in physical order. Each step's left rows, unmatched-right membership, and hash table are discarded
// when the step completes; each consumed input is discarded as soon as nothing reads it again.
func (db *engine) blockingJoinSteps(p *selectPlan, inputs []*rowSpool, env *evalEnv, work []int64, count int, m *costMeter, own *blockingOwner) (*rowSpool, error) {
	n := len(p.rels)
	physical := len(p.phys.relationOrder) == n && (n == 2 || len(p.phys.joinSteps)+1 == n)
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	if physical {
		copy(order, p.phys.relationOrder)
	}
	if physical && count == n-1 && streamIndexedChain(p, order) {
		if own.chain != nil && inputs[order[0]].native != nil {
			return own.chain.indexed(inputs[order[0]], own.spool(), work, m)
		}
		return db.blockingIndexedChain(p, inputs[order[0]], env, work, m, own.spool())
	}
	if n == 2 && count == 1 && p.phys.hashJoin != nil && inputs[0].native != nil && inputs[1].native != nil && (p.joins[0].kind == joinInner || p.joins[0].kind == joinLeft && order[0] == 0) {
		probes := inputs[order[0]].count
		step := typedHashStep{
			left: inputs[order[0]], right: inputs[order[1]],
			lo: p.rels[order[0]].offset, ro: p.rels[order[1]].offset,
			hash: p.phys.hashJoin, onIndices: []int{0},
		}
		if out, err := db.joinTyped(p, step, env, m, own, 0); err != nil || out != nil {
			db.paths.join(true, false, probes)
			if out != nil && db.explainActual != nil {
				count := out.count
				if out.pairs != nil {
					count = int64(len(out.pairs.pairs))
				}
				db.explainActual.join(true, count)
			}
			return out, err
		}
	}
	driver := order[0]
	if n == 2 && own.chain != nil {
		x := own.chain.steps[0]
		// Keep the driver's full-width spool debit until the last probe.
		// Binary loops need no physical padding.
		if inputs[driver].native != nil && (x.dst.spool != nil || inputs[x.inner].native != nil) {
			out := own.spool()
			own.chain.start(0, out)
			placed := inputs[driver].native.placementBytes(len(out.native.source.types))
			hold := m.stateCharge()
			if placed <= int64(out.budget) && hold.tryReserveDirect(placed) {
				defer hold.releaseAll()
				inputs[driver].release()
				return out, x.runStep(0, inputs[driver], inputs[x.inner], work, m)
			}
			db.paths.add("fallback/join", inputs[driver].count, inputs[driver].count, -1)
		}
		own.chain = nil
	}
	rows := own.spool()
	if own.chain == nil || !own.chain.place(inputs[driver], rows, p.rels[driver].offset) {
		if err := inputs[driver].each(func(row storedRow) error {
			return rows.push(placePhysicalRelationRow(p, driver, row))
		}); err != nil {
			return nil, err
		}
	}
	inputs[driver].close()
	inputs[driver] = own.spool()
	for position := 0; position < count; position++ {
		inner := order[position+1]
		if own.chain != nil {
			next, err := own.chain.step(position, rows, inputs[inner], work, m, own)
			if err != nil {
				return nil, err
			}
			if next != nil {
				rows = next
				continue
			}
		}
		var onIndices []int
		var hash *hashJoinPlan
		if physical && n >= 3 {
			onIndices = p.phys.joinSteps[position].onIndices
			hash = p.phys.joinSteps[position].hashJoin
		} else {
			onIndices = []int{position}
			if position == 0 {
				hash = p.phys.hashJoin
			}
		}
		var table *spillHashTable
		if hash != nil {
			var err error
			if table, err = db.buildSpillHashTable(hash, p.rels[inner].offset, 0, inputs[inner], m, own); err != nil {
				return nil, err
			}
		}
		emitLeft, emitRight := blockingStepKinds(p, onIndices)
		if table != nil && !emitRight {
			inputs[inner].close()
			inputs[inner] = own.spool()
		}
		rightMatches := own.stateMap()
		next := own.spool()
		offset := p.rels[inner].offset
		err := rows.each(func(left storedRow) error {
			var candidates *rowSpool
			var err error
			if p.rels[inner].lateral || p.phys.relINLBounds[inner] != nil {
				candidates, err = db.blockingDynamicRight(p, inner, left, env, m, work)
			} else if table != nil {
				candidates, err = table.probe(left, m)
			}
			if err != nil {
				return err
			}
			// The per-left candidates are discarded once this left row's join work is done.
			defer candidates.close()
			source := candidates
			if source == nil {
				source = inputs[inner]
			}
			matched := false
			var ordinal int64
			if err := source.each(func(right storedRow) error {
				if err := m.joinCandidate(table == nil && p.phys.relINLBounds[inner] == nil); err != nil {
					return err
				}
				index := ordinal
				ordinal++
				combined := append(storedRow(nil), left...)
				copy(combined[offset:], right)
				if ok, err := p.testJoinStep(onIndices, combined, env, m); err != nil || !ok {
					return err
				}
				if err := next.push(combined); err != nil {
					return err
				}
				matched = true
				if emitRight {
					if _, err := rightMatches.insert([]Value{IntValue(index)}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
			if emitLeft && !matched {
				return next.push(left)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		if emitRight {
			var ordinal int64
			if err := inputs[inner].each(func(right storedRow) error {
				_, had, err := rightMatches.get([]Value{IntValue(ordinal)})
				ordinal++
				if err != nil || had {
					return err
				}
				return next.push(placePhysicalRelationRow(p, inner, right))
			}); err != nil {
				return nil, err
			}
		}
		old := rows
		rows = next
		db.paths.join(hash != nil, p.phys.relINLBounds[inner] != nil, old.count)
		db.explainActual.joinStep(p, position, hash != nil, next.count, m.Accrued, work)
		inputs[inner].close()
		inputs[inner] = own.spool()
		// The step completed: its left rows, unmatched-right membership, and hash table go.
		old.close()
		rightMatches.close()
		table.close()
	}
	return rows, nil
}

func (p *selectPlan) testJoinStep(onIndices []int, row storedRow, env *evalEnv, m *costMeter) (bool, error) {
	for _, k := range onIndices {
		if on := p.joinOn(k); on != nil {
			if ok, err := on.evalFilter(row, env, m); err != nil || !ok {
				return false, err
			}
		}
	}
	return true, nil
}

func streamIndexedChain(p *selectPlan, order []int) bool {
	if len(order) < 3 || len(order) > 64 || p.phys.joinPkOrdered {
		return false
	}
	for _, inner := range order[1:] {
		if p.phys.relINLBounds[inner] == nil {
			return false
		}
	}
	return safeInnerChain(p)
}

// Walk indexed inner joins depth first. Each active probe retains its
// ordinary spool, while all steps share a single logical expression row.
// Only a complete match enters the output spool (memory.md §6.6).
func (db *engine) blockingIndexedChain(p *selectPlan, driver *rowSpool, env *evalEnv, work []int64, m *costMeter, out *rowSpool) (*rowSpool, error) {
	order := p.phys.relationOrder
	type level struct {
		rows         *sortedRows
		kept, onCost int64
	}
	stack := make([]level, len(order))
	defer func() {
		for i := range stack {
			if stack[i].rows != nil {
				stack[i].rows.close()
			}
		}
	}()
	var err error
	stack[0].rows, err = driver.output()
	if err != nil {
		return nil, err
	}
	start := m.Accrued
	row := make(storedRow, logicalJoinRowWidth(p))
	var spare storedRow
	for depth := 0; depth >= 0; {
		frame := &stack[depth]
		inner := order[depth]
		r := p.rels[inner]
		if frame.rows == nil {
			probe, err := db.blockingDynamicRight(p, inner, row, env, m, work)
			if err != nil {
				return nil, err
			}
			frame.rows, err = probe.output()
			if err != nil {
				probe.close()
				return nil, err
			}
		}
		next, more, err := frame.rows.next()
		if err != nil {
			return nil, err
		}
		if !more {
			frame.rows.close()
			frame.rows = nil
			clear(row[r.offset : r.offset+r.colCount])
			depth--
			continue
		}
		copy(row[r.offset:], next)
		if depth > 0 {
			if err := m.PollStep(); err != nil {
				return nil, err
			}
			before := m.Accrued
			keep, err := p.testJoinStep(p.phys.joinSteps[depth-1].onIndices, row, env, m)
			if err != nil {
				return nil, err
			}
			frame.onCost += m.Accrued - before
			if !keep {
				continue
			}
			frame.kept++
		}
		if depth+1 < len(order) {
			depth++
		} else if err := out.pushMatch(0, 0, row, &spare); err != nil {
			return nil, err
		}
	}
	probes := driver.count
	for _, step := range stack[1:] {
		db.paths.join(false, true, probes)
		probes = step.kept
	}
	// De-interleave join work before publishing inclusive prefix costs.
	if profile := db.explainActual; profile != nil {
		for i, step := range stack[1:] {
			profile.join(false, step.kept)
			start = saturatingCostAdd(start, work[order[i+1]])
			start = saturatingCostAdd(start, step.onCost)
			if i+2 < len(order) {
				profile.recordMeter("Nested Loop", start)
			}
		}
	}
	return out, nil
}

var errBlockingWindowDone = errors.New("blocking join window complete")

// boundedJoinTopN is the bounded lane's PK-ordered join top-N: the left subtree is joined in full,
// then the final step streams its left rows and stops once the OFFSET/LIMIT window fills.
func (db *engine) boundedJoinTopN(p *selectPlan, own *blockingOwner, env *evalEnv, m *costMeter) (*rowSpool, error) {
	startCost := m.Accrued
	n := len(p.rels)
	nway := n >= 3
	order := make([]int, n)
	for i := range order {
		order[i] = i
	}
	if len(p.phys.relationOrder) == n {
		copy(order, p.phys.relationOrder)
	}
	scanOrder := order
	if nway {
		scanOrder = make([]int, n)
		for i := range scanOrder {
			scanOrder[i] = i
		}
	}
	inputs := make([]*rowSpool, n)
	for i := range inputs {
		inputs[i] = own.spool()
	}
	work := make([]int64, n)
	driver, err := db.orderedProbeDriver(p, m)
	if err != nil {
		return nil, err
	}
	if driver != nil {
		work[order[0]] = m.Accrued - startCost
	}
	for _, ri := range scanOrder {
		if driver != nil && ri == order[0] {
			continue
		}
		if p.rels[ri].lateral || p.phys.relINLBounds[ri] != nil {
			continue
		}
		before := m.Accrued
		s, err := db.scanBlockingRel(p, ri, env, m, own)
		if err != nil {
			return nil, err
		}
		inputs[ri] = s
		work[ri] = m.Accrued - before
	}
	rows, err := db.blockingJoinSteps(p, inputs, env, work, n-2, m, own)
	if err != nil {
		return nil, err
	}
	inner := order[n-1]
	var hash *hashJoinPlan
	onIndices := []int{0}
	if nway {
		hash = p.phys.joinSteps[n-2].hashJoin
		onIndices = p.phys.joinSteps[n-2].onIndices
	} else {
		hash = p.phys.hashJoin
	}
	var table *spillHashTable
	if hash != nil && (nway || p.limit == nil || *p.limit != 0) {
		if table, err = db.buildSpillHashTable(hash, p.rels[inner].offset, 0, inputs[inner], m, own); err != nil {
			return nil, err
		}
		inputs[inner].close()
		inputs[inner] = own.spool()
	}
	output := own.spool()
	var filterWork, outputWork, passed, joined, probes int64
	offset := int64(0)
	if p.offset != nil {
		offset = *p.offset
	}
	if p.limit == nil || *p.limit != 0 {
		innerOffset := p.rels[inner].offset
		probe := func(left storedRow) error {
			probes++
			var candidates *rowSpool
			var err error
			if p.rels[inner].lateral || p.phys.relINLBounds[inner] != nil {
				candidates, err = db.blockingDynamicRight(p, inner, left, env, m, work)
			} else if table != nil {
				candidates, err = table.probe(left, m)
			}
			if err != nil {
				return err
			}
			// The per-left candidates are discarded once this left row's join work is done.
			defer candidates.close()
			source := candidates
			if source == nil {
				source = inputs[inner]
			}
			return source.each(func(right storedRow) error {
				if err := m.joinCandidate(table == nil && p.phys.relINLBounds[inner] == nil); err != nil {
					return err
				}
				combined := append(storedRow(nil), left...)
				copy(combined[innerOffset:], right)
				for _, i := range onIndices {
					if on := p.joinOn(i); on != nil {
						v, err := on.evalFilter(combined, env, m)
						if err != nil {
							return err
						}
						if !v {
							return nil
						}
					}
				}
				joined++
				if p.postJoinFilter() != nil {
					before := m.Accrued
					v, err := p.postJoinFilter().evalFilter(combined, env, m)
					filterWork += m.Accrued - before
					if err != nil {
						return err
					}
					if !v {
						return nil
					}
				}
				passed++
				if passed <= offset {
					return nil
				}
				if err := m.Step(); err != nil {
					return err
				}
				before := m.Accrued
				m.Charge(costs.RowProduced)
				projected := make(storedRow, len(p.projections))
				for i, e := range p.projections {
					v, err := e.eval(combined, env, m)
					if err != nil {
						return err
					}
					projected[i] = v
				}
				outputWork += m.Accrued - before
				if err := output.push(projected); err != nil {
					return err
				}
				if p.limit != nil && output.count >= *p.limit {
					return errBlockingWindowDone
				}
				return nil
			})
		}
		if driver == nil {
			err = rows.each(probe)
		} else {
			for err == nil {
				var row storedRow
				row, err = nextProbeDriver(driver, p.relMasks[order[0]], m)
				if row == nil || err != nil {
					break
				}
				work[order[0]] += costs.StorageRowRead
				err = probe(placePhysicalRelationRow(p, order[0], row))
			}
		}
		if err != nil && err != errBlockingWindowDone {
			return nil, err
		}
	}
	if driver != nil {
		db.explainActual.scan(order[0], probes, probes)
	}
	db.paths.join(hash != nil, p.phys.relINLBounds[inner] != nil, probes)
	db.explainActual.streamJoin(hash != nil, table != nil, probes, joined, passed)
	root := selectActualRootNode(p)
	for _, i := range order {
		node := selectActualRelNode(p.rels[i])
		if nway || root != node {
			db.explainActual.record(node, work[i])
		}
	}
	through := m.Accrued - startCost - filterWork - outputWork
	node := "Nested Loop"
	if hash != nil {
		node = "Hash Join"
	}
	if nway || root != node {
		db.explainActual.recordParent(node, through)
	}
	if p.postJoinFilter() != nil && (nway || root != "Filter") {
		db.explainActual.recordParent("Filter", through+filterWork)
	}
	return output, nil
}
