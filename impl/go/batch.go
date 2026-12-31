package jed

import (
	"encoding/binary"
	"math"
)

// Vectorized batch execution (Go-core-internal; CLAUDE.md §2 "execution strategy is a per-core
// free choice"). The PAX + vectorization program's executor track: a single-base-table aggregate
// with no blocking operator beyond the fold runs a columnar fast path instead of the row-at-a-time
// group machinery (executor.go execSelectEmit's isAgg branch). Value stays the fallback currency —
// any shape this file does not specialize takes the existing eager path, byte-identical by
// construction.
//
//   - Stage 1 — WHOLE-TABLE integer/float aggregate (no GROUP BY): folds a decoded column in a tight
//     loop (foldAggBatch) instead of building one transient Value per row + dispatching through the
//     group map.
//   - Stage 2 — GROUP BY: bucket by tuples of integer lane values, canonical
//     float words or exact text, with NULL distinct at each position. Each group retains its first surviving
//     key and folds through the shared accumulators.
//   - A2 — FOLD DURING THE WALK (packed-leaf.md §11 Track A2): a file-backed aggregate (either stage
//     above) folds each scanned row's touched columns — read on demand via colAt straight off the
//     Packed leaves — into its accumulator during ONE tree walk (aggColumnar → pMap.foldScan), NEVER
//     materializing a full-width storedRow OR a per-column lane. Because SUM/COUNT/MIN/MAX/AVG are all
//     single-pass running accumulators (int/decimal exact; float a streaming scan-order total —
//     float.md §7), the aggregate needs O(1) state, so the whole-column gather the lane path once did
//     was pure waste: peak memory drops from O(rows) to O(1) (a full-table count+sum went from ~170 MB
//     of gathered Values to ~0). Cost-neutral by construction — foldScan visits the same nodes and rows
//     as the lane scan, so the page_read / value_decompress (0) / storage_row_read / aggregate_accumulate
//     block is charged identically. Gated to file-backed stores (an in-memory store's row path already
//     shares its rows zero-copy).
//   - A2 PROJECTION FEED (packed-leaf.md §11 Track A2): the same columnar gather for a bare-column
//     PROJECTION scan (`SELECT c0, c3 FROM t [WHERE pk = …]`, no ORDER BY/LIMIT/aggregate) —
//     projectColumnar gathers the projected columns into lanes and returns an emitColumnar emitter that
//     builds each output row directly from the lanes, so the materialize path's full-width storedRow per
//     record is never allocated (the projection's B/op dividend, the sibling of the aggregate one). The
//     emitColumnar drive charges row_produced per emitted row exactly like the emitProject drive over a
//     bare-column projection (a zero-cost slot read).
//   - A3 — FILTER VECTORIZATION (packed-leaf.md §11 Track A3): a WHERE predicate no longer forces the
//     row path. Both lanes evaluate it during the walk in bounded batches or per record,
//     then fold or gather only survivors.
//   - A4 — VARIABLE-WIDTH LANES (packed-leaf.md §11 Track A4, span_filter.go): a touched variable-width
//     column no longer declines the lanes. The WHERE compiles into span atoms evaluated on the stored
//     bytes (IS [NOT] NULL, text/bytea =/<>, array @>/<@/&&) plus generic predicates the scalar
//     rExpr.eval runs verbatim over a scratch row of resolved values, so the filter's operator_eval
//     charges, its 3VL survivor test, AND its result stay byte-identical to the scalar filter loop.
//     COUNT(col) reads only nullness; each admitted record's large-value units are read off its stored
//     tags.
//
// The load-bearing invariant is that BOTH the result multiset AND the deterministic cost
// (CLAUDE.md §8/§13) stay byte-identical to the scalar path; the conformance corpus asserts
// `# cost:` on every core, so a cost divergence fails loudly. Three properties keep it identical:
//   - The scan + WHERE cost is reused verbatim — the scan runs through the same materializeRel
//     (its page_read / value_decompress / storage_row_read block) and the WHERE predicate through
//     the same rExpr.eval (its operator_eval charges + 3VL survivor test). Only the group/fold
//     machinery is replaced.
//   - The fold charges aggregate_accumulate once per (survivor × aggregate) exactly like the scalar
//     loop, in bulk. Each survivor also owes hash_key for each key payload,
//     independently of the physical lookup (cost.md §3).
//   - Group emission order is scan-order-of-first-appearance — IDENTICAL to the scalar insertion
//     order (both bucket the same post-WHERE rows in scan order) — so even a LIMIT without ORDER BY
//     keeps the same rows, not merely the same multiset.
//
// Bulk charges preserve the scalar total. Cancellation is polled at batch boundaries (at most 256
// scan/fold records). Under a cost ceiling or lifetime budget each lane runs as an attempt
// that the row path replaces unless it finishes cleanly under every ceiling (cost.md §6.1,
// execSelectEmit), so a metered query's deterministic abort is still the scalar path's.
//
// A5 — THE LANES WIDENED (packed-leaf.md §11 Track A5; memory.md §5.4, §6.6.1): SUM/AVG over an
// integer or decimal fold on the lane through the shared acc.fold (so their running-sum
// decimal_work is the row path's); a grouped fold on a spill-capable host keeps a bounded group
// table that hands over to the spill structures (the end of this file) and leaves as a spool, which an
// ORDER BY then sorts through the bounded-spill lane's own stage.

// colBatch is a decoded integer column pulled from a set of rows for a vectorized fold. Its int lane
// is filled by striding the inline scalar of each Value (Value.Int, i16/i32/i64 all live there) plus
// a per-row NULL flag. extractIntColumn is the single seam PAX (Stage 3) later turns into a
// near-memcpy from a column-major leaf page — the fold kernels below are unchanged by that.
type colBatch struct {
	n     int
	ints  []int64 // Value.Int strided; meaningful only where !nulls[i]
	nulls []bool  // true == the row's value is NULL (skipped by SUM/MIN/MAX, uncounted by COUNT(expr))
}

// extractIntColumn strides column idx of each row into a colBatch (the int + null lanes). Over the
// current row-major layout this touches each already-decoded Value once; the dense []int64 it
// produces is what lets the fold loops below run without per-cell Value dispatch (and what the Go
// compiler can auto-vectorize). Every value of an integer column is ValInt or ValNull — the
// eligibility gate guarantees an integer operand, so no other Kind reaches here.
func extractIntColumn(rows []storedRow, idx int) colBatch {
	n := len(rows)
	b := colBatch{n: n, ints: make([]int64, n), nulls: make([]bool, n)}
	for i := range rows {
		v := rows[i][idx]
		if v.kind == ValNull {
			b.nulls[i] = true
		} else {
			b.ints[i] = v.num
		}
	}
	return b
}

// vectorizedAggEligible reports whether plan is a shape execVectorizedAgg specializes: a
// single-base-table SUM/COUNT/MIN/MAX/AVG with no DISTINCT / window (a HAVING and an ORDER
// BY are allowed), over a full or primary-key-bounded scan, that is EITHER whole-table (no GROUP BY)
// OR grouped by eligible columns and expressions (memory.md §5.4).
// This plan and column type check charges nothing.
func (db *engine) vectorizedAggEligible(plan *selectPlan) bool {
	if !plan.isAgg {
		return false
	}
	// One base table, no join.
	if len(plan.rels) != 1 || len(plan.joins) != 0 {
		return false
	}
	rel := &plan.rels[0]
	if rel.srf != nil || rel.cte != nil || rel.derived != nil || rel.lateral {
		return false
	}
	// Full scan or a primary-key bound only — an index / GIN / GiST / point-set (OR/IN) bound changes
	// the scan mechanics and residual filter, so it keeps the scalar / eager path (cost.md §3).
	if len(plan.phys.relBounds) > 0 && plan.phys.relBounds[0].needsEagerScan() {
		return false
	}
	// One grouping set, in synthetic row order, with no GROUPING() calls.
	if len(plan.groupSets) != 1 || len(plan.groupingSpecs) != 0 {
		return false
	}
	gset := &plan.groupSets[0]
	if len(gset.keyCols) != len(plan.groupKeys) || len(gset.slotSrc) != len(gset.keyCols) {
		return false
	}
	if len(gset.keyCols) > 0 {
		store := db.lkpStoreScoped(rel.db, rel.tableName)
		if store == nil {
			return false
		}
		for i, col := range gset.keyCols {
			if col != plan.groupKeys[i] || gset.slotSrc[i] != i {
				return false
			}
			ord := col - rel.offset
			if ord < 0 {
				return false
			}
			if j := ord - len(store.colTypes); j >= 0 {
				if j >= len(plan.groupExprs) || !directGroupLaneResult(plan.groupExprTypes[j]) || !discardSafe(plan.groupExprs[j]) {
					return false
				}
				continue
			}
			ct := store.colTypes[ord]
			if ct.Composite || ct.Elem != nil || ct.RangeElem != nil || !(ct.Scalar.classInteger() || leafFloatType(&ct) || leafSpanKey(&ct) || leafBool(&ct) || fixedDecimalColumn(&ct) || variableDecimal(&ct) || directHostGroupKey(ct.Host)) {
				return false
			}
		}
	}
	// No blocking / re-shaping operator beyond the fold (each would add cost the fast path would have
	// to mirror; deferred). LIMIT/OFFSET is honored below via windowBounds, so it need not bail. An
	// ORDER BY is the dispatch gate's to admit (aggregateLaneEligible): only the bounded grouped lane
	// sorts its groups.
	// A HAVING runs over the finalized groups, as the row path's stage does (laneHaving).
	if plan.distinct || plan.distinctOn > 0 || plan.hasWindow {
		return false
	}
	if len(plan.aggSpecs) == 0 {
		return false
	}
	// Only the direct page visitor carries an independent aggregate
	// selection. Unpacked working stores use ordinary aggregation.
	if hasAggregateFilter(plan.aggSpecs) && !db.laneBaseRelPaged(plan) {
		return false
	}
	for i := range plan.aggSpecs {
		if !vectorizedSpecEligible(&plan.aggSpecs[i]) {
			return false
		}
	}
	return true
}

// vectorizedSpecEligible reports whether one aggregate is a specialized numeric kernel: a plain
// (non-DISTINCT, non-ordered-set, non-hypothetical) COUNT(*) / COUNT(col) / SUM / AVG /
// MIN(col) / MAX(col) over a bare column or a discard-safe expression. The decimal folds
// — SUM(i64|decimal) → planSumDecimal and AVG over an integer or decimal → planAvg — charge a
// running-sum-dependent decimal_work, but inside the shared acc.fold, and each accumulator meets its
// group's survivors in scan order on either path, so every fold charges the same amount; MIN/MAX
// fold ANY type through valueCmp.
func vectorizedSpecEligible(spec *aggSpec) bool {
	if spec.distinct || spec.filter != nil && !discardSafe(spec.filter) || spec.osaFrac != nil || spec.hypo != nil || spec.order != nil {
		return false
	}
	switch spec.plan {
	case planCountStar:
		return spec.operand == nil
	case planCount, planSumInt, planSumDecimal, planAvg, planSumFloat32, planSumFloat64,
		planAvgFloat32, planAvgFloat64, planMin, planMax:
		// A bare column, or an expression operand (memory.md §5.4): evaluated per survivor, and safe
		// to discard on a SQL error (cost.md §6.1).
		return spec.operand != nil && (spec.operand.kind == reColumn || discardSafe(spec.operand))
	default:
		// Every other plan keeps the row path — a host aggregate among them (extensibility.md §4.2.3:
		// a statement with one does not take the columnar aggregate lane).
		return false
	}
}

// execVectorizedAgg runs an aggregateLaneEligible plan and returns its synthetic group rows as an
// emitProject buffer (emitAggSyntheticRows): one row for a whole-table grand total, or one per group
// for GROUP BY. It reuses the scalar scan + WHERE for exact cost + survivor
// determination, folds each aggregate over the survivors with a columnar kernel (whole-table) or
// per-group through acc.fold (grouped); the emitter drive then produces the output rows (Guard,
// row_produced, projection eval) under the query's LIMIT/OFFSET window, exactly as for a scalar
// aggregate result. Resident groups can stay in blocks through the sort.
// Spilled groups pass through the bounded-spill lane (memory.md §6.6.1).
func (db *engine) execVectorizedAgg(plan *selectPlan, outer []storedRow, params []Value, ctes cteCtx, rng *stmtRng, meter *costMeter) (emitter, error) {
	env := &evalEnv{exec: db, params: params, outer: outer, rng: rng, ctes: ctes}
	gset := &plan.groupSets[0]

	// A2/A3 columnar fast path (packed-leaf.md §11 Track A2/A3): a page-backed aggregate folds only its
	// touched columns during one walk — never a full-width storedRow. A WHERE predicate is evaluated
	// per record during the walk. Declines (ok=false) to the row path below for an unpacked store.
	// Cost-neutral by construction (aggColumnar charges the identical scan + filter block).
	{
		own := &blockingOwner{db: db}
		var escaped *rowSpool
		defer func() { own.closeAll(escaped) }()
		result, ok, err := db.aggColumnar(plan, gset, env, meter, own)
		if err != nil {
			return emitter{}, err
		}
		if ok {
			return result.emit(plan, env, meter, own, &escaped)
		}
		// The lane declined a grouped fold on a spill-capable host: the bounded-spill lane, never the
		// unbounded row path below.
		db.paths.fallback(len(gset.keyCols) != 0)
		if len(gset.keyCols) != 0 && db.boundedBlockingEligible(plan) {
			return db.execBoundedBlocking(plan, env, meter, false)
		}
	}

	// Row path: scan the single base relation through the same path the eager executor uses, so the
	// page_read / value_decompress / storage_row_read block is charged identically (executor.go
	// materializeRel).
	rows, err := db.materializeRel(plan, 0, params, outer, nil, rng, ctes, meter)
	if err != nil {
		return emitter{}, err
	}

	db.explainActual.scan(0, int64(len(rows)), int64(len(rows)))
	db.explainActual.record(selectActualRelNode(plan.rels[0]), meter.Accrued)
	// WHERE: evaluate the residual predicate per scanned row through the ordinary evaluator, so its
	// operator_eval charges and its 3VL survivor test (keep iff TRUE — the same IsTrue as the scalar
	// WHERE loop) are byte-identical. Filter in place: survivors is a prefix of rows.
	// The same row-buffer accounting as the scalar aggregate branch (memory.md §5).
	mask := plan.relMasks[0]
	survivors := rows
	if plan.filter != nil {
		survivors = rows[:0]
		for _, r := range rows {
			v, ferr := plan.filter.evalFilter(r, env, meter)
			if ferr != nil {
				return emitter{}, ferr
			}
			if v {
				survivors = append(survivors, r)
			} else {
				meter.releaseRowMasked(r, mask)
			}
		}
	}

	if plan.filter != nil {
		db.explainActual.output("Filter", int64(len(survivors)))
		db.explainActual.recordMeter("Filter", meter.Accrued)
	}
	// Build synthetic rows [keys…, aggregate results…] in first-appearance order.
	// The projection reads each result positionally, as on the row path.
	db.paths.rowAggregate(len(gset.keyCols) != 0, int64(len(survivors)))
	var srows []storedRow
	if len(gset.keyCols) == 0 {
		accs := newAccsForSpecs(plan.aggSpecs, db.session.timeZone)
		// The whole-table group's entry (memory.md §6.2), returned once the group is finalized.
		charge := meter.stateCharge()
		defer charge.releaseAll() // includes cancellation during the fallback fold
		if charge.active() {
			if err := charge.reserve(meter, memEntryBytes(nil)); err != nil {
				return emitter{}, err
			}
		}
		for i := range plan.aggSpecs {
			if ferr := foldAggBatch(accs[i], &plan.aggSpecs[i], survivors, env, meter); ferr != nil {
				return emitter{}, ferr
			}
		}
		srow, ferr := finalizeGroup(nil, accs)
		charge.releaseAll()
		if ferr != nil {
			return emitter{}, ferr
		}
		srows = []storedRow{srow}
	} else {
		srows, err = db.groupByLaneKey(plan, gset, survivors, env, meter)
		if err != nil {
			return emitter{}, err
		}
	}
	if err := admitAggRows(srows, meter); err != nil {
		return emitter{}, err
	}
	releaseRowsMasked(meter, survivors, mask)
	return orderAggSyntheticRows(plan, srows, env, meter)
}

// emitGroupSpool transfers the finalized output to the cursor, leaving
// all intermediate spools with the blocking owner.
func (db *engine) emitGroupSpool(plan *selectPlan, spool *rowSpool, env *evalEnv, meter *costMeter, own *blockingOwner, escaped **rowSpool) (emitter, error) {
	var err error
	if plan.having != nil {
		if spool, err = db.blockingHaving(plan, spool, env, meter, own); err != nil {
			return emitter{}, meter.costFirst(err)
		}
	}
	db.explainActual.output("Aggregate", spool.count)
	if db.explainActual != nil && selectActualRootNode(plan) != "Aggregate" {
		db.explainActual.recordMeter("Aggregate", meter.Accrued)
	}
	if len(plan.order) > 0 {
		if spool, err = db.blockingOrder(plan, spool, env, meter, own); err != nil {
			return emitter{}, meter.costFirst(err)
		}
		if db.explainActual != nil && selectActualRootNode(plan) != "Sort" {
			db.explainActual.recordMeter("Sort", meter.Accrued)
		}
	}
	return emitGroupWindow(plan, spool, escaped)
}

func emitGroupWindow(plan *selectPlan, spool *rowSpool, escaped **rowSpool) (emitter, error) {
	total := spool.count
	start := int64(0)
	if plan.offset != nil {
		start = min(*plan.offset, total)
	}
	count := total - start
	if plan.limit != nil {
		count = min(count, *plan.limit)
	}
	sorted, err := spool.output()
	if err != nil {
		return emitter{}, err
	}
	*escaped = spool
	for i := int64(0); i < start; i++ {
		if _, _, err := sorted.next(); err != nil {
			sorted.close()
			return emitter{}, err
		}
	}
	return emitter{sorted: sorted, mode: emitSorted, end: count}, nil
}

// admitAggRows admits the finalized synthetic group rows of a vectorized aggregate as a row buffer
// (memory.md §5.1).
func admitAggRows(srows []storedRow, meter *costMeter) error {
	if !meter.queryMemoryActive() {
		return nil
	}
	for _, r := range srows {
		if err := meter.admitRow(r); err != nil {
			return err
		}
	}
	return nil
}

// emitAggSyntheticRows emits the synthetic grouped rows (a whole-table grand total or one per group)
// under the query's LIMIT/OFFSET window as an emitProject buffer: the drive charges Guard, row_produced,
// then the projection list per windowed row (the §3 asymmetry — only emitted rows are projected +
// charged), exactly as for a scalar aggregate result, and the eager drive admits each output row and
// releases the group rows (memory.md §5). Both foldAggBatch and aggColumnar
// use the same window bounds as ordinary buffered projection, keeping
// emission and cost identical across the three paths.
// orderAggSyntheticRows is emitAggSyntheticRows after an ORDER BY over the groups of the unbounded
// form: the eager aggregate branch's own stage — each order-expression value appended to its group
// row and admitted, then the in-place sort (memory.md §5.4).
//
// A HAVING runs first, as the row path's stage does (memory.md §5.4): over each admitted group row in
// creation order, once every group is finalized, releasing each dropped row.
func orderAggSyntheticRows(plan *selectPlan, srows []storedRow, env *evalEnv, meter *costMeter) (emitter, error) {
	if plan.having != nil {
		kept := srows[:0]
		for _, srow := range srows {
			if err := meter.PollStep(); err != nil {
				return emitter{}, err
			}
			v, err := plan.having.evalFilter(srow, env, meter)
			if err != nil {
				return emitter{}, err
			}
			if v {
				kept = append(kept, srow)
			} else {
				meter.releaseRow(srow)
			}
		}
		srows = kept
	}
	env.exec.explainActual.output("Aggregate", int64(len(srows)))
	if env.exec.explainActual != nil && selectActualRootNode(plan) != "Aggregate" {
		env.exec.explainActual.recordMeter("Aggregate", meter.Accrued)
	}
	if len(plan.order) > 0 {
		chargeOrderInput(meter, plan, int64(len(srows)))
		if err := materializeOrderExprs(srows, plan.orderExprs, env, meter); err != nil {
			return emitter{}, err
		}
		if err := meter.costFirst(sortRows(srows, plan.order, meter.query, meter)); err != nil {
			return emitter{}, err
		}
		if env.exec.explainActual != nil && selectActualRootNode(plan) != "Sort" {
			env.exec.explainActual.recordMeter("Sort", meter.Accrued)
		}
	}
	return emitAggSyntheticRows(plan, srows), nil
}

func emitAggSyntheticRows(plan *selectPlan, srows []storedRow) emitter {
	start, end := plan.windowBounds(int64(len(srows)))
	return emitter{src: srows, start: start, end: end, mode: emitProject}
}

// aggColumnar runs the columnar aggregate lane (packed-leaf.md §11 Tracks A2–A4): it walks the single
// base relation's bound once, evaluates any WHERE per record as a span filter (laneFilter — atoms on the
// stored bytes, generic predicates over a reusable scratch row), and folds each survivor's touched
// columns straight into its accumulator — never a full-width storedRow, and COUNT(col) reads only
// nullness — returning the finalized synthetic rows: the whole-table grand total or one row per group.
// Returns ok=false (declining to the caller's row path) when the store is in-memory (its Decoded leaves
// share their rows zero-copy on the row path, so a lane gather would only add allocation), or when a
// needed column index is out of range / unmasked (a safety net, never expected for an eligible plan —
// e.g. a non-zero relation offset). Cost-neutral by construction: same page_read (same node visits,
// plus each admitted record's chain pages), value_decompress, storage_row_read (× rowCount),
// operator_eval (the filter over each scanned row), aggregate_accumulate (× selected inputs), and
// row_produced as the row path.
//
// On a spill-capable host a grouped fold is bounded (memory.md §6.6.1): its group table is measured
// and charged as a resident keyed state map would be, hands over to the spill structures (owned by
// own) past work_mem or when the account turns a reservation away, and its groups come back as a
// spool. Resident groups can instead leave as synthetic rows or typed columns.
func (db *engine) aggColumnar(plan *selectPlan, gset *groupSetPlan, env *evalEnv, meter *costMeter, own *blockingOwner) (groupOutput, bool, error) {
	rel := &plan.rels[0]
	store := db.lkpStoreScoped(rel.db, rel.tableName)
	if store == nil {
		return groupOutput{}, false, nil
	}
	// Packed-page stores include committed memory databases. Unpacked working stores decline.
	if store.paging == nil {
		return groupOutput{}, false, nil
	}
	mask := plan.relMasks[0]
	// A touched variable-width column adds each admitted record's large-value units (chain pages,
	// decompress slabs) to the scan block, read off its stored tag (Track A4).
	spillable := anySpillableMasked(store.colTypes, mask)
	unitCols := spillUnitCols(store.colTypes, mask)
	// Every column the fold reads (each aggregate operand + the group key) must be a valid, masked
	// table ordinal — else its gathered lane would be nil. For a single base table these are 0-based
	// table ordinals in [0, K); the check also declines a (never-expected) non-zero relation offset.
	need := func(idx int) bool { return idx >= 0 && idx < len(mask) && mask[idx] }
	for i := range plan.aggSpecs {
		if op := plan.aggSpecs[i].operand; op != nil && op.kind == reColumn && !need(op.index) {
			return groupOutput{}, false, nil
		}
	}
	// Resolve the union of expression inputs once per selected row.
	// Computed keys occupy synthetic slots after the stored columns.
	var keyInputs laneInputs
	if len(plan.groupExprs) > 0 {
		reads := newColumnReads(store.colTypes)
		for _, e := range plan.groupExprs {
			reads.collect(e)
		}
		for c, read := range reads.body {
			if (read || reads.metadata != nil && reads.metadata[c]) && !need(c) {
				return groupOutput{}, false, nil
			}
		}
		keyInputs = reads.inputs(mask)
	}
	keyCols := keyInputs.cols
	for _, col := range gset.keyCols {
		if col < len(mask) && !need(col) {
			return groupOutput{}, false, nil
		}
	}

	// Determine the scan bound exactly as materializeRel does: a PK-range bound, or the full scan. An
	// empty bound (a contradictory PK predicate) admits no rows — skip the scan entirely (0 pages/rows),
	// matching materializeRel's `if !empty` guard.
	scan := true
	b := unboundedBound()
	if sb := plan.phys.relBounds[0]; sb != nil && sb.pk != nil {
		var empty bool
		if b, empty = db.buildKeyBound(sb.pk, env.params, env.outer, nil); empty {
			scan = false
		}
	}
	// A PK point bound is a point descent: one index_fetch with the block (cost.md §3).
	var fetchCost int64
	if scan {
		fetchCost = costs.IndexFetch * int64(store.pointFetches(b))
	}

	grouped := len(gset.keyCols) != 0
	zone := db.session.timeZone

	// Fold each scanned row's touched columns straight into its accumulator during ONE tree walk — no
	// per-column lane is materialized, so an aggregate needs only per-group state
	// (float.md §7, packed-leaf.md §11). The WHERE compiles once into span atoms over the stored bytes
	// plus generic predicates over a reusable scratch row (Track A4) — byte-identical survivors +
	// operator_eval to the row path's evalFilter.
	var accs []*acc // whole-table grand-total accumulators (grouped == false)
	if !grouped {
		accs = newAccsForSpecs(plan.aggSpecs, zone)
	}
	var groupedFold *groupFold
	var groups []laneGroup // Row groups in first-seen order, up to any dense promotion.
	index := newLaneGroupIndex()
	keys := make([]Value, len(gset.keyCols))
	keyIdx := 0
	if grouped {
		keyIdx = gset.keyCols[0]
		if len(keys) == 1 && keyIdx < len(mask) && leafBinaryKey(&store.colTypes[keyIdx]) {
			index.fixedBytes, _ = store.colTypes[keyIdx].hostBytesWidth()
		}
	}
	// Charge each resident group for its base, text key bytes and any
	// variable decimal or MIN/MAX state (memory.md §6.6.1). On spill-capable
	// hosts, exceeding work_mem or failing a reservation hands the table
	// and the rest of the scan to the spill structures.
	bounded := grouped && db.boundedBlockingEligible(plan)
	budget := int64(db.session.workMem)
	var groupBase int64
	variable := make([]bool, len(plan.aggSpecs))
	if bounded {
		groupBase = laneGroupBaseBytes(plan.aggSpecs, zone) + int64(len(keys)-1)*memoryValue
		for s := range plan.aggSpecs {
			variable[s] = accIsVariable(&plan.aggSpecs[s])
		}
	}
	var resident int64
	rejected := false
	var spilled *laneGroupSpill
	var span *laneFilter
	if plan.filter != nil {
		span = compileLaneFilter(plan.filter, store.colTypes, mask, env)
	}
	scratch := newScratchRow(len(mask))
	// COUNT(col) reads only nullness. A direct key, a computed argument
	// and an extremum can all read the same body. Share its first
	// successful resolution with the filter and the other consumers.
	reuse := laneReuse(store.colTypes, span != nil)
	opRead := make([]operandRead, len(plan.aggSpecs))
	opCol := make([]int, len(plan.aggSpecs))
	operandInputs := make([]laneInputs, len(plan.aggSpecs))
	exprOps := laneEvaluatesExpressions(plan)
	var filterInputs []laneInputs
	if hasAggregateFilter(plan.aggSpecs) {
		filterInputs = make([]laneInputs, len(plan.aggSpecs))
		for i := range plan.aggSpecs {
			if f := plan.aggSpecs[i].filter; f != nil {
				reads := newColumnReads(store.colTypes)
				reads.collect(f)
				filterInputs[i] = reads.inputs(mask)
			}
		}
	}
	stampInputs := exprOps
	if span == nil && len(gset.keyCols)+len(opRead) > 1 {
		for c, touched := range mask {
			if touched && stringPayload(store.colTypes[c]) {
				reuse[c] = true
				stampInputs = true
			}
		}
	}
	var lengths []*arrayLength
	var characters []*characterLength
	if exprOps {
		characters = characterLengthReaders(plan.aggSpecs, store.colTypes, mask)
	}
	if !grouped && exprOps {
		lengths = cardinalityReaders(plan.aggSpecs, store.colTypes, mask)
	}
	for s := range plan.aggSpecs {
		op := plan.aggSpecs[s].operand
		switch {
		case op == nil:
			opRead[s] = operandNone
		case lengths != nil && lengths[s] != nil:
			opRead[s], opCol[s] = operandCardinality, lengths[s].col
		case characters != nil && characters[s] != nil:
			opRead[s], opCol[s] = operandCharacters, characters[s].col
		case op.kind != reColumn:
			// Evaluated over the scratch row: the columns it reads, resolved once per record (shared
			// with a filter that read them).
			opRead[s] = operandExpr
			reads := newColumnReads(store.colTypes)
			reads.collect(op)
			operandInputs[s] = reads.inputs(mask)
			if arg := op.storedLengthArg(store.colTypes, mask); arg != nil {
				opRead[s], opCol[s] = operandLength, arg.index
			}
		case plan.aggSpecs[s].plan == planCount:
			opRead[s], opCol[s] = operandNullness, op.index
		case reuse[op.index]:
			opRead[s], opCol[s] = operandReuse, op.index
		case plan.aggSpecs[s].plan == planSumInt && foldIntegerType(&store.colTypes[op.index]):
			opRead[s], opCol[s] = operandIntegerSum, op.index
		default:
			opRead[s], opCol[s] = operandLeaf, op.index
			// SUM/AVG can fold a fixed decimal slot or a short value
			// directly from its stored bytes (packed-leaf.md §11 Track A5).
			if p := plan.aggSpecs[s].plan; p == planSumDecimal || p == planAvg {
				ty := &store.colTypes[op.index]
				if ty.Host == nil && !ty.Composite && ty.Elem == nil && ty.RangeElem == nil && ty.Scalar.IsDecimal() {
					opRead[s] = operandDecimal
				}
			}
		}
	}
	unitPages, unitSlabs := 0, 0
	// The group table: the whole-table group's entry up front and an unbounded grouped entry as each
	// group is created (memory.md §6.2), returned after the last group is finalized; the bounded
	// table's state-map measure (§6.6.1), returned at its hand-over or after its last finalize.
	charge := meter.stateCharge()
	defer charge.releaseAll()
	if !grouped && charge.active() {
		if err := charge.reserve(meter, memEntryBytes(nil)); err != nil {
			return groupOutput{}, false, err
		}
	}

	nsurv := 0
	rowCount, nodes := 0, 0
	visited := 0
	// What the folds themselves have charged (decimal work, long comparisons), and whether the scan
	// stopped on a filter error — for the exact accounting of a failed statement below.
	var foldLive int64
	var run hostFoldRun
	var settled int // survivors whose transitions were settled by the reader
	// Every survivor creates or finds its group, even on a complete
	// FILTER miss. Only selected transitions receive this charge.
	accumulation := func() int64 {
		return costs.AggregateAccumulate * (int64(nsurv-settled)*int64(len(plan.aggSpecs)) - run.skipped)
	}
	filterFailed := false
	if scan {
		var batch *hostBatch
		var outputs []hostFoldOutput
		var keySlot *hostBatchSlot
		var keyFunc *hostFuncEntry
		if exprOps {
			batch = newFoldBatch(plan.groupExprs, plan.aggSpecs, db.session.env.hosts, store.colTypes, env)
			if batch != nil {
				outputs = batch.outputs
				if len(keys) == 1 && keyIdx == len(mask) && len(plan.groupExprs) == 1 && len(batch.slots) > 0 && batch.slots[0].node == plan.groupExprs[0] {
					keySlot = &batch.slots[0]
					keyFunc = keySlot.node.hostEntry(db.session.env.hosts)
					if keyFunc.typedResult(keySlot.node) {
						keySlot.typed = keyFunc
					}
				}
				if span != nil {
					batch.filter = compileTypedWhere(plan, store.colTypes, env)
				}
			}
		}
		// The visitor handles predicates that cannot be precomputed, a
		// partial window and the entire spill suffix in operand order.
		keep := func(n *pnode, i, s int) (bool, error) {
			f := plan.aggSpecs[s].filter
			if f == nil {
				return true, nil
			}
			if err := filterInputs[s].fill(n, i, scratch); err != nil {
				return false, err
			}
			v, err := f.eval(scratch.vals, env, meter)
			if err != nil {
				return false, err
			}
			if !v.isTrue() {
				run.skipped++
				return false, nil
			}
			return true, nil
		}
		// operand reads aggregate s's operand for record i of n.
		operand := func(n *pnode, i, s int) (Value, error) {
			v := NullValue()
			switch opRead[s] {
			case operandNullness:
				if !n.colIsNull(i, opCol[s]) {
					v = BoolValue(true)
				}
			case operandLeaf, operandIntegerSum, operandDecimal:
				return n.colAtResolved(i, opCol[s])
			case operandReuse:
				return scratch.shared(n, i, opCol[s])
			case operandCardinality:
				return lengths[s].read(n, i, scratch, meter)
			case operandCharacters:
				return characters[s].read(n, i, scratch, meter)
			case operandLength:
				if p, at := n.stored(i); p != nil {
					if size, ok := p.stringLength(at, opCol[s]); ok {
						if err := guardLength(meter); err != nil {
							return Value{}, err
						}
						return plan.aggSpecs[s].operand.lengthFromBytes(size), nil
					}
				}
				// Dirty records and suspect headers use ordinary deferred evaluation.
				fallthrough
			case operandExpr:
				op := plan.aggSpecs[s].operand
				if batch == nil || batch.ready(op) == nil {
					if err := operandInputs[s].fill(n, i, scratch); err != nil {
						return v, err
					}
				}
				return op.eval(scratch.vals, env, meter)
			}
			return v, nil
		}
		// foldOperand folds record i's operand of aggregate s into a.
		foldOperand := func(a *acc, n *pnode, i, s int) error {
			if plan.aggSpecs[s].filter != nil {
				if apply, err := keep(n, i, s); !apply {
					return err
				}
			} else if outputs != nil {
				var pending *int64
				if run.end != 0 {
					pending = &run.fold
				}
				if used, err := outputs[s].fold(a, n, i, meter, pending); used {
					return err
				}
			}
			switch opRead[s] {
			case operandIntegerSum:
				x, present := n.indexInteger(i, opCol[s])
				if !present {
					return nil
				}
				return a.addInt(x)
			case operandDecimal:
				if ok, err := n.foldDecimalAt(i, opCol[s], a, meter); ok {
					return err
				}
			}
			v, e := operand(n, i, s)
			if e != nil {
				return e
			}
			return a.fold(v, meter)
		}
		checkpoint := func() error {
			if err := meter.Checkpoint(); err != nil {
				return err
			}
			pending := costs.StorageRowRead*int64(visited) + costs.PageRead*int64(unitPages) +
				costs.ValueDecompress*int64(unitSlabs) + accumulation()
			if meter.pendingTrips(pending) {
				meter.Charge(pending)
				return meter.Guard()
			}
			return nil
		}
		// A fixed tuple lookup interns the next ordinal on a miss.
		// Both typed and ordinary positions must agree after a handoff.
		var fixedKeys *fixedGroupIndex
		findGroup := func() (int, bool) {
			if fixedKeys == nil {
				return index.lookup(keys)
			}
			id := fixedKeys.internValues(keys, len(groups), nil, nil)
			return id, id != len(groups)
		}
		// The packed index can defer registration until the first record
		// callback. Decimal and floating-point folds need live accumulators.
		registerGroup := func(gi int) {
			g := &groups[gi]
			if fixedKeys == nil {
				index.insert(g.keys(), gi)
			}
			if index.compact != nil {
				index.compact.add(gi)
			} else if g.accs == nil {
				g.accs = newAccsForSpecs(plan.aggSpecs, zone)
			}
		}
		addGroup := func(g laneGroup) int {
			gi := len(groups)
			groups = append(groups, g)
			resident += groupBase + g.payload()
			registerGroup(gi)
			return gi
		}
		// Resident callback windows and the record visitor share the same
		// group ordinals, admission rules and handover point.
		admitGroup := func(key []Value) (int, error) {
			if bounded {
				if !charge.tryReserveDirect(groupBase + keyPayload(key)) {
					rejected = true
				}
			} else if charge.active() {
				if err := charge.reserve(meter, memEntryBytes(key)); err != nil {
					return 0, err
				}
			}
			return addGroup(newLaneGroup(key)), nil
		}
		resizeGroup := func(delta int64) bool {
			resident += delta
			if delta > 0 {
				if !charge.tryReserveDirect(delta) {
					rejected = true
				}
			} else if delta < 0 {
				charge.release(-delta)
			}
			return resident <= budget && !rejected
		}
		handover := func() error {
			if run.end != 0 {
				run.settle(meter, &foldLive)
			}
			run.bound = 0
			charge.releaseAll()
			sp, err := db.laneGroupHandover(groups, index.compact, own)
			if err != nil {
				return err
			}
			spilled = sp
			groupedFold, fixedKeys = nil, nil
			if index.compact != nil {
				// The leaf closure can outlive the in-memory group table.
				*index.compact = hostWindowGroups{}
			}
			groups, index = nil, laneGroupIndex{}
			return nil
		}
		var leaf leafFold
		// Decimal keys need both coefficient words. The older expression
		// scratch and the index seeded from a row prefix use single words.
		packed, decimalKey := true, false
		for _, t := range plan.groupExprTypes {
			decimalKey = decimalKey || t.kind == rtDecimal
		}
		for _, col := range gset.keyCols {
			if col < len(store.colTypes) && fixedDecimalColumn(&store.colTypes[col]) {
				decimalKey = true
				continue
			}
			if col < len(store.colTypes) && !leafGroupKey(&store.colTypes[col]) && !leafBinaryKey(&store.colTypes[col]) {
				packed = false
				break
			}
		}
		var native *packedGroupKeys
		var expr *leafExpressions
		// A stored mixed key can use the same compact index as a
		// computed key. Preserve the specialized all-integer reader.
		if packed && len(plan.groupExprs) == 0 && !decimalKey && len(gset.keyCols) >= 2 && len(gset.keyCols) <= 3 {
			var layouts [3]layoutClass
			for j, c := range gset.keyCols {
				layouts[j], _ = typedLayout(&store.colTypes[c])
			}
			if shortTextShape(layouts[:len(gset.keyCols)]) {
				native = bindPackedGroupKeys(plan, store.colTypes, env)
			}
		}
		if packed && (decimalKey || len(plan.groupExprs) > 0) {
			native = bindPackedGroupKeys(plan, store.colTypes, env)
			if native == nil && decimalKey {
				packed = false
			} else if native == nil {
				expr = bindLeafExpressions(plan.groupExprs, keyCols, store.colTypes, env)
				packed = expr != nil
			}
		}
		var counts []int
		var lengthTests []lengthTest
		// These specialized reductions require one selection for all
		// outputs. Independent inputs use the window bound below.
		if filterInputs == nil && !grouped {
			if !spillable && plan.filter == nil {
				counts = countColumns(plan.aggSpecs, store.colTypes)
			} else if spillable {
				lengthTests = span.lengthCounts(plan.aggSpecs, unitCols)
			}
		}
		coverage := db.paths.newLeafCoverage()
		path := "aggregate/packed"
		if counts != nil {
			path = "scan/metadata"
			leaf = func(n *pnode, first, last int) (int, error) {
				if n.packed == nil {
					return 0, nil
				}
				for i := first; i < last; {
					if visited&255 == 0 {
						if err := checkpoint(); err != nil {
							return i - first, err
						}
					}
					end := min(last, i+256-(visited&255))
					for slot, c := range counts {
						count := end - i
						if c >= 0 {
							count = countFixed(n.packed.dirs.regions[c].bitmap, i, end)
						}
						accs[slot].count += int64(count)
					}
					visited += end - i
					nsurv += end - i
					i = end
				}
				return last - first, nil
			}
		} else if lengthTests != nil {
			var bound int64
			for _, test := range lengthTests {
				bound += test.cost
			}
			leaf = func(n *pnode, first, last int) (int, error) {
				if n.packed == nil {
					return 0, nil
				}
				for i := first; i < last; {
					if visited&255 == 0 {
						if err := checkpoint(); err != nil {
							return i - first, err
						}
					}
					end := min(last, i+256-(visited&255))
					if meter.pendingTrips(int64(end-i) * bound) {
						return i - first, nil
					}
					next, kept, pages, slabs, cost := countLengths(n.packed, lengthTests, i, end)
					meter.Charge(cost)
					unitPages += pages
					unitSlabs += slabs
					visited += next - i
					nsurv += kept
					for _, a := range accs {
						a.count += int64(kept)
					}
					if next != end {
						return next - first, nil
					}
					i = end
				}
				return last - first, nil
			}
		} else if col, calls := packedCardinality(lengths, plan.aggSpecs); calls > 0 && plan.filter == nil && filterInputs == nil {
			leaf = func(n *pnode, first, last int) (int, error) {
				if n.packed == nil {
					return 0, nil
				}
				r := n.packed.dirs.regions[col].lazy
				if r == nil || r.kind != regionArr {
					return 0, nil
				}
				for i := first; i < last; {
					if visited&255 == 0 {
						if err := checkpoint(); err != nil {
							return i - first, err
						}
					}
					end := min(last, i+256-(visited&255))
					units := costs.OperatorEval * int64(calls) * int64(end-i)
					if meter.pendingTrips(units) {
						return i - first, nil
					}
					if err := foldArrayLengths(r.raw[i:end], accs, meter); err != nil {
						return i - first, err
					}
					meter.Charge(units)
					foldLive += units
					nsurv += end - i
					visited += end - i
					i = end
				}
				return last - first, nil
			}
		} else if packed && filterInputs == nil {
			stageTotals := bounded && charge.active() && meter.cancel == nil
			fold, ok := compileGroupRangeFold(plan, store.colTypes, unitCols, env, keyCols, stageTotals)
			// Preserve ordered cancellation checks for exact additions.
			if fold.decimalGrowth != 0 && meter.cancel != nil {
				ok = false
			}
			if ok && grouped {
				path = "group/packed"
				groupedFold = &groupFold{decimalGrowth: fold.decimalGrowth, leafFilter: fold.leafFilter, key: keyIdx, types: fold.types, specs: fold.specs, operands: fold.operands, extrema: fold.extrema}
				// Do not pin a retired fold across the remaining scan or spill.
				defer func() { groupedFold.releaseDense() }()
				groupedFold.reuse = sharedAggregates(fold.specs, nil, meter, true)
				// An independent mask per group would widen the same float
				// slots and build their order words once for every key.
				for _, s := range fold.specs {
					if s.plan != planCountStar && s.plan != planCount && leafFloatType(&fold.types[s.operand.index]) {
						groupedFold.floatValues = true
						break
					}
				}
				if native != nil {
					path = "group/typed"
					native.coverage = coverage
					groupedFold.nativeKeys = native
					groupedFold.initBatchIndex(&native.keys, &native.batch, gset.keyCols)
				} else if len(keys) > 1 || expr != nil {
					groupedFold.tuple = newTupleGroups(gset.keyCols, store.colTypes)
					groupedFold.tuple.expr = expr
				} else if t := &store.colTypes[keyIdx]; leafSpanKey(t) {
					groupedFold.text = newTextGroups()
					if t.Host != nil {
						groupedFold.text.binary = t
					}
				}
				entry := groupBase
				if !bounded {
					entry = memEntryBytes(keys)
				}
				leaf = func(n *pnode, first, last int) (int, error) {
					p := groupedFold
					if p == nil || decimalKey && len(groups) != 0 || n.packed == nil || !p.eligible(n.packed.dirs) {
						return 0, nil
					}
					l := n.packed.dirs
					for i := first; i < last; {
						if visited&255 == 0 {
							if err := checkpoint(); err != nil {
								return i - first, err
							}
						}
						end := min(last, i+256-(visited&255))
						if !p.prepare(l, i, end, groups, index.words, index.null, meter) {
							return i - first, nil
						}
						// Even 2^32 copies of MinInt32 fit in int64. Bound
						// every prefix, including rows before the dense fold.
						if p.dense != nil && p.selection.sum && uint64(visited)+uint64(end-i) > 1<<32 {
							return i - first, nil
						}
						// Reserve enough for every intermediate prefix in this batch.
						growth := int64(p.kept) * p.decimalGrowth
						bytes := int64(p.added)*entry + p.keyBytes
						if t := p.extrema; t != nil && p.kept != 0 {
							t.source.load(l, i, end-i)
							for j := range p.added {
								g := p.pendingGroup(j)
								t.entries[j] = entry + p.entryPayload(p.dense.n+j, &g)
							}
							if err := t.preparePacked(p.dense.selected, nil, p, meter, p.charge); err != nil {
								return i - first, err
							}
						}
						if p.kept != 0 {
							delta, ok := reserveGroupBatch(p.extrema, charge, bounded, bytes, budget-resident-growth)
							if !ok {
								return i - first, nil
							}
							// Group registration below adds the entry sizes.
							resident += delta - bytes
						}
						if p.added != 0 {
							if p.dense != nil {
								resident += int64(p.added)*groupBase + p.keyBytes
								p.commitGroups()
							} else {
								for j := range p.n {
									g := &p.masks[j]
									if g.index < 0 {
										g.index = addGroup(laneGroup{key: g.key})
									}
								}
							}
						}
						// Count all committed work except WHERE, including decimal
						// additions whose charge depends on the running prefix.
						before := meter.Accrued
						if t := p.extrema; t != nil && p.kept != 0 {
							t.commit(nil, p.dense, meter)
						}
						if err := p.accumulate(l, i, end, groups, meter); err != nil {
							return i - first, err
						}
						if bounded && p.decimalGrowth != 0 && p.kept != 0 {
							resident += p.dense.growth
						}
						foldLive += meter.Accrued - before - p.filterCost
						nsurv += p.kept
						visited += end - i
						i = end
					}
					return last - first, nil
				}
			} else if ok && fold.selection.mode == leafMulti {
				reuse := sharedAggregates(fold.specs, nil, meter, false)
				multi := fold.bindMulti(accs, reuse)
				multi.shareWideInput()
				if multi.operands != nil {
					path = "aggregate/typed"
				}
				leaf = func(n *pnode, first, last int) (int, error) {
					if n.packed == nil || !multi.eligible(n.packed.dirs) {
						return 0, nil
					}
					for i := first; i < last; {
						if visited&255 == 0 {
							if err := checkpoint(); err != nil {
								return i - first, err
							}
						}
						end := min(last, i+256-(visited&255))
						before := meter.Accrued
						rows, kept, err := multi.fold(n.packed.dirs, i, end, meter)
						if err != nil || rows == 0 {
							return i - first, err
						}
						reuse.restore(accs)
						foldLive += meter.Accrued - before - multi.filterCost
						nsurv += kept
						visited += rows
						i += rows
					}
					return last - first, nil
				}
			} else if ok {
				col, predicate, selection := fold.column, fold.predicate, fold.selection
				needValues := selection.mode != leafCountSum || selection.sum || selection.filtered && predicate < 0
				trackRuns := coverage != nil && needValues && col >= 0 && predicate < 0 &&
					(selection.mode != leafCountSum || selection.sum || selection.span != math.MaxUint32)
				leaf = func(n *pnode, first, last int) (int, error) {
					var region *paxRegion
					var nulls []byte
					var cross crossLeaf32
					if col >= 0 {
						if n.packed == nil {
							return 0, nil
						}
						region = &n.packed.dirs.regions[col]
						if !region.canFold32() {
							return 0, nil
						}
						if !zeroBytes(region.bitmap) {
							nulls = region.bitmap
						}
						if predicate >= 0 {
							cross.filter = &n.packed.dirs.regions[predicate]
							if !cross.filter.canFold32() {
								return 0, nil
							}
							cross.plain = cross.filter.width == 4 && !cross.filter.isFOR && zeroBytes(cross.filter.bitmap) && nulls == nil
						}
					}
					// Split at the same global checkpoints as the record callback, including
					// when a previous leaf used the fallback or ended partway through a batch.
					countRuns := trackRuns && nulls == nil && region.exc == nil
					var run leafRun32
					for i := first; i < last; {
						if visited&255 == 0 {
							if err := checkpoint(); err != nil {
								return i - first, err
							}
						}
						end := min(last, i+256-(visited&255))
						if !needValues {
							// COUNT alone only needs nullness, even at a stored exception.
							run.n = end - i
						} else {
							run = region.run32(i, end)
							end = i + run.n
						}
						kept := end - i
						switch {
						case col < 0: // COUNT(*) alone needs no column.
							for _, a := range accs {
								a.count += int64(kept)
							}
						case selection.mode != leafCountSum:
							var folded bool
							var err error
							kept, folded, err = cross.foldMinMax(selection, &run, nulls, i, &store.colTypes[col], accs, meter)
							if err != nil || !folded {
								return i - first, err
							}
						default:
							var folded bool
							if predicate >= 0 {
								kept, folded = cross.fold(selection, &run, i, nulls, accs, meter)
							} else {
								kept, folded = selection.fold(&run, nulls, i, accs, meter)
							}
							if !folded {
								return i - first, nil // resume at i with the ordinary record callback
							}
						}
						// Count the encoded run only when this kernel consumed its
						// complete payload. Shared inputs are decoded once.
						if countRuns {
							coverage.runs++
							coverage.decoded += int64(run.n)
							coverage.bytes += int64(len(run.body))
						}
						visited += end - i
						nsurv += kept
						i = end
					}
					return last - first, nil
				}
			}
		}
		leaf = coverage.measure(leaf, path)
		var batchEnd int
		var selected *typedScan
		specialized := leaf != nil
		if batch != nil {
			selected = batch.filter
			reduce := !grouped && !spillable && filterInputs == nil && len(outputs) > 0
			for i := range outputs {
				reduce = reduce && outputs[i].direct != nil
			}
			var window *hostFoldWindow
			label := "aggregate/typed"
			if len(plan.groupExprs) == 0 {
				if !reduce && !spillable && len(outputs) > 0 {
					window = batch.bindWindow(gset.keyCols, store.colTypes, plan.aggSpecs, env)
				}
				run.bound = batch.foldBound(plan.aggSpecs, store.colTypes, gset.keyCols, span != nil)
				if run.bound == 0 {
					reduce, window = false, nil
				}
				if window != nil && grouped {
					label = "group/typed"
					index.compact = window.group
					if len(keys) == 2 || len(keys) == 3 {
						var classes [3]layoutClass
						for j, slot := range window.group.slots {
							classes[j] = window.batch.columns[slot].class
						}
						fixedKeys = newFixedGroupIndex(classes[:len(keys)])
					}
					index.compact.lookup = func(row int) (int, bool, error) {
						for j, slot := range window.group.slots {
							keys[j] = window.batch.columns[slot].value(row)
						}
						if gi, found := findGroup(); found {
							return gi, true, nil
						}
						gi, err := admitGroup(keys)
						return gi, !bounded || resizeGroup(0), err
					}
					if bounded {
						index.compact.resize = resizeGroup
					}
				}
			}
			// The record visitor can take over any unconsumed suffix,
			// including a window with a prefetched error.
			leaf = func(n *pnode, first, last int) (int, error) {
				if run.end != 0 {
					run.settle(meter, &foldLive)
				}
				batch.reset()
				batchEnd = last
				if selected != nil {
					selected.node, selected.first, selected.left = n, first, 0
					selected.bound = selected.acceptsLeaf(n)
				}
				if !reduce && window == nil || run.bound == 0 || selected != nil && !selected.bound {
					return 0, nil
				}
				for i := first; i < last; {
					if visited%typedBatchRows == 0 {
						if err := checkpoint(); err != nil {
							return i - first, err
						}
					}
					end := min(last, i+typedBatchRows-visited%typedBatchRows)
					if window != nil {
						read, kept, err := window.fold(batch, n, i, end, accs, env, meter, &run)
						run.settle(meter, &foldLive)
						visited += read
						nsurv += kept
						if read == 0 || err != nil {
							return i + read - first, err
						}
						i += read
						if bounded && (resident > budget || rejected) {
							return i - first, handover()
						}
						batch.reset()
						continue
					}
					kept, ok, err := batch.reduceWindow(n, i, end, accs, env, meter, run.bound, &foldLive)
					if !ok {
						return i - first, nil
					}
					nsurv += kept
					visited += end - i
					if err != nil {
						return end - first, err
					}
					i = end
				}
				return last - first, nil
			}
			if reduce || window != nil {
				leaf = coverage.measure(leaf, label)
				specialized = true
			}
			env.hostBatch = batch
		}
		// When no specialized reduction can cover the complete list,
		// feed the same bounded consumer as projected inputs. Keep the
		// existing scan checkpoints, group account and spill owner.
		var shared *aggregateWindow
		if exprOps && !specialized && !db.laneTools().relationsOff {
			shared = bindAggregateScan(plan, env, store.colTypes, accs, meter, charge, bounded)
		}
		if shared != nil {
			batch, outputs, keySlot, selected, env.hostBatch = nil, nil, nil, nil, nil
			label := "aggregate/typed"
			if shared.groups != nil {
				label = "group/typed"
				groupedFold = shared.groups.fold
				defer groupedFold.releaseDense()
			}
			leaf = coverage.measure(func(n *pnode, first, last int) (int, error) {
				if shared.reader == nil || n.packed == nil || !shared.reader.accepts(n.packed.dirs) {
					return 0, nil
				}
				for i := first; i < last; {
					if visited%typedBatchRows == 0 {
						if err := checkpoint(); err != nil {
							return i - first, err
						}
					}
					end := min(last, i+typedBatchRows-visited%typedBatchRows)
					if int64(visited)+int64(end-i) > math.MaxUint32 {
						return i - first, nil
					}
					before := meter.Accrued
					kept, filter, ok, err := shared.fold(n.packed.dirs, i, end-i, meter, coverage)
					if !ok {
						return i - first, nil
					}
					foldLive += meter.Accrued - before - filter
					if shared.groups != nil {
						resident = shared.groups.resident
					}
					settled += kept
					nsurv += kept
					visited += end - i
					if err != nil {
						return end - first, err
					}
					i = end
				}
				return last - first, nil
			}, label)
		}
		var werr error
		rowCount, nodes, werr = store.rows.foldScanWithLeaf(b, store.integerFoldSrc(mask), leaf, func(n *pnode, i int) error {
			if shared != nil && shared.reader != nil {
				// Retire the provisional index. The callback prefix belongs
				// to this uncommitted window, in WHERE survivor order.
				shared.reader = nil
				if shared.pending != nil {
					shared.pending.host.detachResults()
				}
			}
			if run.end != 0 && i == run.end {
				run.settle(meter, &foldLive)
			}
			if groupedFold != nil && groupedFold.dense != nil {
				// A record can add groups or hand the table over to spill.
				// Materialize all compact states before either can happen.
				p := groupedFold
				groupedFold = nil
				if err := p.materializeDense(&groups, registerGroup, meter); err != nil {
					return err
				}
				p.releaseDense()
			}
			if visited&255 == 0 {
				if err := checkpoint(); err != nil {
					return err
				}
			}
			visited++
			if spillable {
				p, d := n.recordScanUnitsCols(i, unitCols, store.colTypes, store.cap, mask)
				unitPages += p
				unitSlabs += d
			}
			if span != nil {
				var fv, handled bool
				if run.end != 0 {
					run.filter += selected.charges[i-selected.first]
					fv, handled = selected.selectedAt(i), true
				} else if selected != nil && selected.bound {
					fv, handled = selected.keepForFold(i, batchEnd, meter)
				}
				if handled {
					scratch.nextRecord()
				} else {
					var e error
					fv, e = span.keep(n, i, scratch, env, meter)
					if e != nil {
						filterFailed = true
						return e
					}
				}
				if !fv {
					return nil
				}
			} else if stampInputs {
				scratch.nextRecord() // no filter started a scratch record
			}
			nsurv++
			if shared != nil && shared.pending != nil {
				env.hostBatch = shared.pending.nextAnswer()
				if env.hostBatch == nil {
					shared.pending = nil
				}
			}
			if batch != nil {
				if run.end == 0 {
					batch.setInput(i, nil, n, min(batchEnd, i+typedBatchRows), env, meter)
					run.start(batch, i, visited, meter)
				}
				if run.end != 0 && !batch.foldReady(i) {
					run.settle(meter, &foldLive)
					batch.row = i
				}
			}
			foldStart := meter.Accrued
			if !grouped {
				for s := range opRead {
					if e := foldOperand(accs[s], n, i, s); e != nil {
						return e
					}
				}
				foldLive += meter.Accrued - foldStart
				return nil
			}
			// Resolve each component in grouping order, before any operands.
			var ready bool
			var gi int
			var found bool
			if keySlot != nil {
				var err error
				keys[0], ready, err = keySlot.groupKey(keyFunc, i, meter)
				if err != nil {
					return err
				}
			} else if index.fixedBytes != 0 {
				gi, found = index.lookupFixedBytes(n, i, gset.keyCols[0])
				if found {
					// Exact body equality. Charge the same typed key as
					// the ordinary decoder without allocating another copy.
					keys[0], ready = groups[gi].key, true
				}
			}
			if !ready {
				if err := keyInputs.fill(n, i, scratch); err != nil {
					return err
				}
				for j, c := range gset.keyCols {
					var err error
					if c < len(mask) && reuse[c] {
						keys[j], err = scratch.shared(n, i, c)
					} else if c < len(mask) {
						keys[j], err = n.colAtResolved(i, c)
					} else {
						keys[j], err = plan.groupExprs[c-len(mask)].eval(scratch.vals, env, meter)
					}
					if err != nil {
						return err
					}
				}
			}
			if err := chargeHashKeys(meter, keys); err != nil {
				return err
			}
			if spilled != nil {
				// Handed over: the per-row step blockingAggregate runs — load the group's state, fold
				// each aggregate, store it back.
				state, e := spilled.state(keys, plan.aggSpecs, zone)
				if e != nil {
					return e
				}
				for s := range opRead {
					if apply, err := keep(n, i, s); !apply {
						if err != nil {
							return err
						}
						continue
					}
					v, e := operand(n, i, s)
					if e != nil {
						return e
					}
					if e := laneGroupSpillFold(state, s, plan.aggSpecs[s], v, zone, meter); e != nil {
						return e
					}
				}
				foldLive += meter.Accrued - foldStart
				return spilled.groups.put(keys, state)
			}
			if !found {
				gi, found = findGroup()
			}
			if !found {
				var err error
				gi, err = admitGroup(keys)
				if err != nil {
					return err
				}
			}
			a := groups[gi].accs
			if index.compact != nil {
				a = index.compact.restore(gi)
			}
			for s := range opRead {
				if !variable[s] {
					if e := foldOperand(a[s], n, i, s); e != nil {
						return e
					}
					continue
				}
				before := accVariableBytes(a[s])
				if e := foldOperand(a[s], n, i, s); e != nil {
					return e
				}
				resizeGroup(accVariableBytes(a[s]) - before)
			}
			if index.compact != nil {
				index.compact.save(gi)
			}
			foldLive += meter.Accrued - foldStart
			// Past work_mem, or once the account turns a reservation away, the table hands over like
			// any spill structure: its whole charge is returned first.
			if bounded && (resident > budget || rejected) {
				return handover()
			}
			return nil
		})
		if run.end != 0 {
			run.settle(meter, &foldLive)
		}
		env.hostBatch = nil
		coverage.publish(db.paths)
		if coverage != nil && plan.filter != nil && coverage.packed > 0 {
			label := "filter/column"
			if batch != nil || shared != nil {
				label = "filter/typed"
			}
			db.paths.add(label, coverage.packed, 0, -1)
		}
		if grouped {
			db.paths.remainder(coverage, visited, "group/column", "fallback/group", false)
		} else {
			db.paths.remainder(coverage, visited, "aggregate/column", "fallback/aggregate", false)
		}
		if werr != nil {
			if e, ok := werr.(*EngineError); ok && e.Code() == "57014" {
				// Bulk accrual must not erase work already done by a canceled scan.
				meter.Charge(costs.PageRead*int64(nodes+unitPages) + fetchCost + costs.ValueDecompress*int64(unitSlabs) + costs.StorageRowRead*int64(visited))
				meter.Charge(accumulation())
			} else if filterFailed && meter.canBatchCosts() && !exprOps {
				// A filter error leaves what the row path would have accrued at the same error (cost.md
				// §6.2). The row path scans the whole bound, then filters, then folds: so the whole scan
				// block and every row read are owed, and nothing the folds charged. (Under a ceiling, or
				// with an expression operand, this run is an attempt the caller discards.)
				meter.refund(foldLive)
				if err := store.chargeWholeBound(b, mask, meter); err != nil {
					return groupOutput{}, false, err
				}
			}
			return groupOutput{}, false, werr
		}
	}

	// Charge the identical cost totals: the scan block (page_read × (nodes + chain pages) — the same
	// node visits; value_decompress × slabs; storage_row_read × rowCount) and aggregate_accumulate once
	// per selected aggregate input, in bulk (charge order is invisible: the caller accepts the lane's result
	// only where the totals decide — cost.md §6.1). Filter work was settled inside the scan,
	// either by the predicate itself or together with the callback run.
	scanCost := costs.PageRead*int64(nodes+unitPages) + fetchCost + costs.ValueDecompress*int64(unitSlabs) + costs.StorageRowRead*int64(rowCount)
	meter.Charge(scanCost)
	if db.explainActual != nil {
		db.explainActual.selection(int64(rowCount), int64(nsurv))
		db.explainActual.record(selectActualRelNode(plan.rels[0]), scanCost)
		if plan.filter != nil {
			db.explainActual.recordMeter("Filter", meter.Accrued-foldLive)
		}
	}
	meter.Charge(accumulation())

	if spilled != nil {
		out, e := db.laneGroupFinish(spilled, plan.aggSpecs, own, meter)
		if e != nil {
			return groupOutput{}, false, e
		}
		return groupOutput{spool: out}, true, nil
	}
	if grouped {
		out, err := finishGroups(plan, store.colTypes, groups, groupedFold, index.compact, env, meter, bounded)
		if err != nil {
			return groupOutput{}, false, err
		}
		charge.releaseAll()
		return out, true, nil
	}
	srow, e := finalizeGroup(nil, accs)
	if e != nil {
		return groupOutput{}, false, e
	}
	charge.releaseAll()
	return groupOutput{rows: []storedRow{srow}}, true, nil
}

// operandRead is how the columnar aggregate lane reads one aggregate's operand per record
// (packed-leaf.md §11 Track A4), decided once per statement.
type operandRead uint8

const (
	operandNone        operandRead = iota // COUNT(*): no operand
	operandNullness                       // COUNT(col): only the column's nullness
	operandLeaf                           // read straight from the leaf (a deferred value resolved)
	operandIntegerSum                     // SUM over a signed slot, without constructing a Value
	operandDecimal                        // SUM/AVG over stored decimal bytes
	operandReuse                          // a column shared by a filter, key or another operand
	operandCardinality                    // cardinality of a stored array
	operandCharacters                     // character count of unpadded text
	operandLength                         // direct byte or bit length from the record header
	operandExpr                           // an expression, evaluated over the scratch row
)

// vectorizedProjectEligible reports whether plan is a shape projectColumnar specializes: a bare-column
// projection over a single base table with no join / aggregate / window / DISTINCT / ORDER BY / LIMIT /
// OFFSET and no index/GIN/GiST bound — i.e. a plain `SELECT c0, c3, … FROM t [WHERE …]` whose output is
// the (optionally filtered) scan-order rows narrowed to a column subset. A residual filter is allowed
// (A3): projectColumnar filters during the scan. Pure plan inspection (charges
// nothing), so a bail is free and the general materialize path runs with identical results + cost; the
// store / paging / column-range gates live in projectColumnar, which declines to that path.
// LIMIT/OFFSET is excluded deliberately: a LIMIT with no ORDER BY streams with an early exit
// (streamingScanEligible), which projectColumnar's whole-table gather must not steal.
func (db *engine) vectorizedProjectEligible(plan *selectPlan) bool {
	if plan.isAgg || plan.hasWindow || plan.distinct {
		return false
	}
	// One base table, no join.
	if len(plan.rels) != 1 || len(plan.joins) != 0 {
		return false
	}
	rel := &plan.rels[0]
	if rel.srf != nil || rel.cte != nil || rel.derived != nil || rel.lateral {
		return false
	}
	// No ORDER BY / LIMIT / OFFSET (those route to a streaming / sort / index path). A residual filter is
	// fine — projectColumnar vectorizes it (A3).
	if len(plan.order) != 0 || plan.limit != nil || plan.offset != nil {
		return false
	}
	// Full scan or a primary-key bound only — an index / GIN / GiST / point-set (OR/IN) bound changes
	// the scan mechanics and residual filter, so it keeps the eager path (cost.md §3).
	if len(plan.phys.relBounds) > 0 && plan.phys.relBounds[0].needsEagerScan() {
		return false
	}
	// Every projection must be a bare column reference: a bare reColumn evaluates to row[index] with zero
	// operator_eval, so gathering it from a dense lane is cost-identical. An expression projection
	// (`c0 + 1`, a function call) charges operator_eval and needs a row — it keeps the row path.
	if len(plan.projections) == 0 {
		return false
	}
	for _, p := range plan.projections {
		if p.kind != reColumn {
			return false
		}
	}
	return true
}

// projectColumnar runs the columnar projection lane for a vectorizedProjectEligible plan (packed-leaf.md
// §11 Tracks A2–A4): it walks the single base relation's bound once, evaluates WHERE with the shared
// selection bitmap or the ordinary record filter, and gathers survivors into dense lanes.
// When dest is provided, gather directly into owned blocks. In both cases emission
// charges each output row after the scan and gather reservation complete.
// Returns ok=false (declining to the caller's row path) for an in-memory store (its Decoded leaves share
// rows zero-copy, so a lane gather would only add allocation), or a projection column that is out of
// range / unmasked (a safety net, never expected — a projected column is touched, hence masked).
// Cost-neutral by construction: same page_read (same node visits, plus each admitted record's chain
// pages) / value_decompress / storage_row_read (× rowCount) / operator_eval (the filter over each scanned
// record) as the row path, then row_produced per emitted row charged by the emitColumnar drive — exactly
// the emitProject drive over a bare-column projection.
func (db *engine) projectColumnar(plan *selectPlan, env *evalEnv, meter *costMeter, dest *typedRelation) (emitter, bool, error) {
	rel := &plan.rels[0]
	store := db.lkpStoreScoped(rel.db, rel.tableName)
	if store == nil {
		return emitter{}, false, nil
	}
	// Packed-page stores include committed memory databases (see aggColumnar).
	if store.paging == nil {
		return emitter{}, false, nil
	}
	mask := plan.relMasks[0]
	// Each projected column must be a valid, masked table ordinal — else its gathered lane would be nil.
	// For a single base table a projection's reColumn index is a 0-based table ordinal in [0, K); a
	// projected column is always touched (hence masked), so this holds — the check also declines a
	// (never-expected) synthetic slot or non-zero relation offset.
	projCols := make([]int, len(plan.projections))
	gather := make([]bool, len(mask))
	for i, p := range plan.projections {
		idx := p.index
		if idx < 0 || idx >= len(mask) || !mask[idx] {
			return emitter{}, false, nil
		}
		projCols[i] = idx
		gather[idx] = true
	}
	var gatherCols []int
	for c := range gather {
		if gather[c] {
			gatherCols = append(gatherCols, c)
		}
	}
	// A touched variable-width column adds each admitted record's large-value units (chain pages,
	// decompress slabs) to the scan block, read off its stored tag (Track A4).
	spillable := anySpillableMasked(store.colTypes, mask)
	unitCols := spillUnitCols(store.colTypes, mask)

	// Determine the scan bound exactly as materializeRel does: a PK-range bound, or the full scan. An
	// empty bound (a contradictory PK predicate) admits no rows — skip the scan entirely (0 pages/rows).
	scan := true
	b := unboundedBound()
	if len(plan.phys.relBounds) > 0 {
		if sb := plan.phys.relBounds[0]; sb != nil && sb.pk != nil {
			var empty bool
			if b, empty = db.buildKeyBound(sb.pk, env.params, env.outer, nil); empty {
				scan = false
			}
		}
	}
	// A PK point bound is a point descent: one index_fetch with the block (cost.md §3).
	var fetchCost int64
	if scan {
		fetchCost = costs.IndexFetch * int64(store.pointFetches(b))
	}
	// No bitmap can amortize its setup on a unique key. Leave the
	// record filter lazy too, so an absent key allocates neither.
	point := b.isPoint()
	var span *laneFilter
	var scratch *scratchRow
	lanes := projectionLanes{gather: gatherCols}
	if dest != nil {
		lanes.initOwned(dest, projCols, len(mask))
	} else {
		lanes.cols = make([][]Value, len(mask))
	}
	rowCount, nodes, unitPages, unitSlabs := 0, 0, 0, 0
	visited := 0
	// Whether the scan stopped on a filter error (for the exact accounting below).
	filterFailed := false
	if scan {
		checkpoint := func() error {
			if err := meter.Checkpoint(); err != nil {
				return err
			}
			pending := costs.StorageRowRead*int64(visited) + costs.PageRead*int64(unitPages) + costs.ValueDecompress*int64(unitSlabs)
			if meter.pendingTrips(pending) {
				meter.Charge(pending)
				return meter.Guard()
			}
			return nil
		}
		var leaf leafFold
		var p *leafProjection
		if !point && (plan.filter != nil || dest != nil) {
			p = compileLeafProjection(plan, store.colTypes, unitCols, env)
		}
		if p != nil {
			leaf = func(n *pnode, first, last int) (int, error) {
				if !p.bind(n.packed) {
					return 0, nil
				}
				// A filtered gather can still use the bitmap with ordinary decoders.
				p.direct = dest != nil && lanes.accepts(n.packed)
				if !p.direct && !p.selection.filtered {
					return 0, nil
				}
				for i := first; i < last; {
					if visited&255 == 0 {
						if err := checkpoint(); err != nil {
							return i - first, err
						}
					}
					end := min(last, i+256-(visited&255))
					rows, err := p.gatherBatch(n, i, end, &lanes, meter)
					visited += rows
					i += rows
					if err != nil || rows == 0 {
						return i - first, err
					}
				}
				return last - first, nil
			}
		}
		var err error
		rowCount, nodes, err = store.rows.foldScanWithLeaf(b, store.scanSrc(), leaf, func(n *pnode, i int) error {
			if visited&255 == 0 {
				if err := checkpoint(); err != nil {
					return err
				}
			}
			visited++
			if spillable {
				p, d := n.recordScanUnitsCols(i, unitCols, store.colTypes, store.cap, mask)
				unitPages += p
				unitSlabs += d
			}
			if point && !spillable && dest == nil {
				row, err := store.readMasked(n, i, mask, nil)
				if err != nil {
					return err
				}
				if plan.filter != nil {
					keep, err := plan.filter.evalFilter(row, env, meter)
					if err != nil {
						filterFailed = true
						return err
					}
					if !keep {
						return nil
					}
				}
				for _, c := range gatherCols {
					lanes.cols[c] = row[c : c+1 : c+1]
				}
				lanes.rows = 1
				return nil
			}
			if span == nil && plan.filter != nil {
				span = compileLaneFilter(plan.filter, store.colTypes, mask, env)
				scratch = newScratchRow(len(mask))
				lanes.reuse = laneReuse(store.colTypes, true)
			}
			if span != nil {
				keep, err := span.keep(n, i, scratch, env, meter)
				if err != nil {
					filterFailed = true
					return err
				}
				if !keep {
					return nil
				}
			}
			return lanes.appendRow(n, i, scratch)
		})
		if err != nil {
			if e, ok := err.(*EngineError); ok && e.Code() == "57014" {
				meter.Charge(costs.PageRead*int64(nodes+unitPages) + fetchCost + costs.ValueDecompress*int64(unitSlabs) + costs.StorageRowRead*int64(visited))
			} else if filterFailed && meter.canBatchCosts() {
				// A filter error leaves what the row path would have accrued at the same error (cost.md
				// §6.2): it scans the whole bound before it filters.
				if cerr := store.chargeWholeBound(b, mask, meter); cerr != nil {
					return emitter{}, false, cerr
				}
			}
			return emitter{}, false, err
		}
	}
	// Charge the scan cost block identically to materializeRel + scanSource: page_read × (nodes + chain
	// pages), value_decompress × slabs, storage_row_read × rowCount. On the unmetered lane (the caller
	// gates) this bulk charge reproduces the scanSource's per-row accrual. The filter's operator_eval
	// was charged per scanned record inside the walk.
	scanCost := costs.PageRead*int64(nodes+unitPages) + fetchCost + costs.ValueDecompress*int64(unitSlabs) + costs.StorageRowRead*int64(rowCount)
	meter.Charge(scanCost)
	// The gathered lanes are operator state, reserved once the bulk gather completes (memory.md §6.5)
	// and returned when the emission completes.
	charge := meter.stateCharge()
	if charge.active() {
		if err := charge.reserve(meter, lanes.keyBytes()); err != nil {
			return emitter{}, false, err
		}
	}
	if db.paths != nil {
		if point {
			built := int64(-1)
			if !spillable && dest == nil {
				built = int64(rowCount)
			}
			db.paths.add("scan/point", int64(rowCount), built, -1)
		} else if dest != nil {
			// A scan projecting directly into a derived input or CTE is
			// both the physical read and the projection. A scratch filter
			// can reconstruct only part of a row, with no reliable count.
			built := int64(0)
			if scratch != nil {
				built = -1
			} else if plan.filter != nil {
				db.paths.add("filter/typed", int64(rowCount), 0, -1)
			}
			db.paths.add("scan/column", int64(rowCount), built, -1)
			db.paths.add("project/typed", int64(rowCount), 0, -1)
		} else {
			db.paths.add("project/column", int64(rowCount), -1, -1)
		}
	}
	if dest != nil {
		lanes.owned.publish()
		db.laneTools().typed.packedProjectionRows += uint64(lanes.owned.packedRows)
	}
	if p := db.explainActual; p != nil {
		if p.cachedRoot == plan {
			p.gather = projectionCounts{read: int64(rowCount), scanCost: scanCost, complete: true}
		} else {
			p.selection(int64(rowCount), int64(lanes.rows))
			root, scan := selectActualRootNode(plan), selectActualRelNode(plan.rels[0])
			if root != scan {
				p.record(scan, scanCost)
			}
			if plan.filter != nil && root != "Filter" {
				p.recordMeter("Filter", meter.Accrued)
			}
		}
	}
	return emitter{cols: lanes.cols, projCols: projCols, start: 0, end: int64(lanes.rows), mode: emitColumnar, colCharge: charge}, true, nil
}

// newAccsForSpecs builds one accumulator per aggregate spec (whole-table or one group), via the same
// newAccFromSpec the scalar group machinery uses — so acc state + finalize are identical.
func newAccsForSpecs(specs []aggSpec, zone zoneRef) []*acc {
	accs := make([]*acc, len(specs))
	for i := range specs {
		accs[i] = newAccFromSpec(specs[i], zone)
	}
	return accs
}

// finalizeGroup builds one synthetic output row [key…, agg results…] from a group's key values (nil
// for the whole-table grand total) and its finalized accumulators. Eligible specs are never
// ordered-set / hypothetical / GROUPING, so acc.finalize alone yields the result (no osaFrac / hypo
// / mask handling — those shapes are gated out).
func finalizeGroup(keys []Value, accs []*acc) (storedRow, error) {
	return aggregateReuse(nil).finalizeRow(keys, accs)
}

func (r aggregateReuse) finalizeRow(keys []Value, accs []*acc) (storedRow, error) {
	srow := make([]Value, 0, len(keys)+len(accs))
	srow = append(srow, keys...)
	for j, a := range accs {
		if r.duplicate(j) {
			srow = append(srow, srow[len(keys)+int(r[j].result)-1])
			continue
		}
		v, ferr := a.finalize(nil) // no host aggregate takes the columnar lane
		if ferr != nil {
			return nil, ferr
		}
		srow = append(srow, v)
	}
	return srow, nil
}

// Keep original key values on the groups. The equality index assigns
// the same ordinals to record visits and compact typed transitions.
type laneGroupIndex struct {
	compact    *hostWindowGroups // optional typed states addressed by these ordinals
	fixedBytes int               // width of a single stored bytewise key, zero after spill
	words      map[int64]int
	text       map[string]int
	tuples     *keyMap[int]
	null       int
}

func newLaneGroupIndex() laneGroupIndex {
	return laneGroupIndex{words: make(map[int64]int), null: -1}
}

// A byte-backed host value carries its type id in num, unlike inline
// host integers. The column's type is fixed for this entire index.
func laneSpanValue(v Value) bool {
	_, span := v.ref.(string)
	return v.kind == ValText || v.kind == ValHost && span
}

// Probe the existing string index with a borrowed fixed slot or its
// base-plus-offset word. Misses still decode and retain a typed key.
func (idx *laneGroupIndex) lookupFixedBytes(n *pnode, i, c int) (int, bool) {
	p, row := n.stored(i)
	if p == nil {
		return 0, false
	}
	r, w := &p.dirs.regions[c], idx.fixedBytes
	if r.width != w || r.elided || r.isBits || p.dirs.isNull(c, row) {
		return 0, false
	}
	if r.isFOR {
		var buf [8]byte
		if w > len(buf) {
			return 0, false
		}
		binary.BigEndian.PutUint64(buf[:], r.forValue(row))
		id, ok := idx.text[string(buf[8-w:])]
		return id, ok
	}
	id, ok := idx.text[string(r.body[row*w:(row+1)*w])]
	return id, ok
}

// Native and carried scalars have the same equality. Preserve the
// original SQL value in the group for output and spill.
func laneSingleKey(keys []Value) (Value, bool) {
	if len(keys) != 1 {
		return Value{}, false
	}
	k := keys[0]
	if k.kind == ValHost {
		if v, carried := k.hostCarried(); carried {
			return v, v.isFloat() || v.kind == ValDecimal
		}
	}
	return k, true
}

// The column has one fixed type. A decimal's canonical string is its
// entire equality key, with no need for a tuple tag or another copy.
func laneStringKey(k Value) string {
	if k.kind == ValDecimal {
		return k.decimal().canonicalString()
	}
	return k.str()
}

func (idx *laneGroupIndex) lookup(keys []Value) (int, bool) {
	k, single := laneSingleKey(keys)
	if !single {
		if idx.tuples == nil {
			return 0, false
		}
		return idx.tuples.get(makeRowKey(keys))
	}
	switch {
	case k.IsNull():
		return idx.null, idx.null >= 0
	case k.kind == ValDecimal || laneSpanValue(k):
		i, ok := idx.text[laneStringKey(k)]
		return i, ok
	default:
		i, ok := idx.words[laneGroupKey(k)]
		return i, ok
	}
}

func (idx *laneGroupIndex) insert(keys []Value, id int) {
	k, single := laneSingleKey(keys)
	if !single {
		if idx.tuples == nil {
			idx.tuples = newKeyMap[int]()
		}
		idx.tuples.set(makeRowKey(keys), id)
		return
	}
	switch {
	case k.IsNull():
		idx.null = id
	case k.kind == ValDecimal || laneSpanValue(k):
		if idx.text == nil {
			idx.text = make(map[string]int)
		}
		idx.text[laneStringKey(k)] = id
	default:
		idx.words[laneGroupKey(k)] = id
	}
}

// groupByLaneKey buckets survivors by the same key as the packed scan.
// Groups finalize in first-appearance order. NULLs match in the same position.
func (db *engine) groupByLaneKey(plan *selectPlan, gset *groupSetPlan, survivors []storedRow, env *evalEnv, meter *costMeter) ([]storedRow, error) {
	keys := make([]Value, len(gset.keyCols))
	var groups []laneGroup
	index := newLaneGroupIndex()
	// The group table's entries (memory.md §6.2): all groups are finalized before any group row is
	// admitted, so the whole table is returned after the last finalize.
	charge := meter.stateCharge()
	defer charge.releaseAll()

	env.hostBatch = newFoldBatch(plan.groupExprs, plan.aggSpecs, db.session.env.hosts, nil, nil)
	defer func() { env.hostBatch = nil }()
	meter.Charge(costs.AggregateAccumulate * int64(len(survivors)) * int64(len(plan.aggSpecs)))
	for ri, r := range survivors {
		if ri&255 == 0 {
			if err := meter.Checkpoint(); err != nil {
				return nil, err
			}
		}
		if env.hostBatch != nil {
			env.hostBatch.setRow(ri, survivors, min(len(survivors), ri+typedBatchRows), env, meter)
		}
		for j, c := range gset.keyCols {
			if c < len(r) {
				keys[j] = r[c]
			} else {
				v, err := plan.groupExprs[c-len(r)].eval(r, env, meter)
				if err != nil {
					return nil, err
				}
				keys[j] = v
			}
		}
		if err := chargeHashKeys(meter, keys); err != nil {
			return nil, err
		}
		gi, found := index.lookup(keys)
		if !found {
			if charge.active() {
				if err := charge.reserve(meter, memEntryBytes(keys)); err != nil {
					return nil, err
				}
			}
			gi = len(groups)
			index.insert(keys, gi)
			g := newLaneGroup(keys)
			g.accs = newAccsForSpecs(plan.aggSpecs, db.session.timeZone)
			groups = append(groups, g)
		}
		// Fold each aggregate into this row's group. acc.fold charges nothing for the eligible plans
		// (COUNT/SUM-int/float/MIN/MAX) — the aggregate_accumulate was charged in bulk above — and a
		// bare-column operand's value is r[operand.index] (== operand.eval, which charges 0). COUNT(*)
		// has no operand; fold ignores the value.
		accs := groups[gi].accs
		for i := range plan.aggSpecs {
			v := NullValue()
			if op := plan.aggSpecs[i].operand; op != nil && op.kind == reColumn {
				v = r[op.index]
			} else if op != nil {
				// An expression operand, evaluated over the survivor's row (charging its operators, as
				// the row path does per survivor).
				var ferr error
				if v, ferr = op.eval(r, env, meter); ferr != nil {
					return nil, ferr
				}
			}
			if ferr := accs[i].fold(v, meter); ferr != nil {
				return nil, ferr
			}
		}
	}

	out := make([]storedRow, 0, len(groups))
	for i := range groups {
		if i&255 == 0 {
			if err := meter.Checkpoint(); err != nil {
				return nil, err
			}
		}
		meter.Charge(costs.StateEntry)
		srow, ferr := finalizeGroup(groups[i].keys(), groups[i].accs)
		if ferr != nil {
			return nil, ferr
		}
		out = append(out, srow)
	}
	charge.releaseAll()
	return out, nil
}

// foldAggBatch folds one WHOLE-TABLE aggregate over the survivor rows into acc, reconstructing
// exactly the state the scalar fold (executor.go acc.fold) would leave so acc.finalize is unchanged.
// It charges aggregate_accumulate once per survivor (the scalar loop charges it per (row × spec)),
// bulk on the unmetered lane. COUNT/SUM-int stride the int lane via a colBatch; MIN/MAX and the
// float SUM/AVG folds run over the raw Values (valueCmp, or a collated MIN/MAX's sort-key compare /
// floatSum.add — matching the scalar arm exactly).
func foldAggBatch(a *acc, spec *aggSpec, survivors []storedRow, env *evalEnv, meter *costMeter) error {
	meter.Charge(costs.AggregateAccumulate * int64(len(survivors)))
	if err := meter.Checkpoint(); err != nil {
		return err
	}
	if op := spec.operand; op != nil && op.kind != reColumn {
		// An expression operand: evaluated over each survivor's row (charging its operators, as the
		// row path does per survivor) and folded through the shared acc.fold.
		env.hostBatch = newHostBatch([]*rExpr{op}, env.exec.session.env.hosts)
		defer func() { env.hostBatch = nil }()
		for i := range survivors {
			if i&255 == 0 {
				if err := meter.Checkpoint(); err != nil {
					return err
				}
			}
			if env.hostBatch != nil {
				env.hostBatch.setRow(i, survivors, min(len(survivors), i+typedBatchRows), env, meter)
			}
			v, err := op.eval(survivors[i], env, meter)
			if err != nil {
				return err
			}
			if err := a.fold(v, meter); err != nil {
				return err
			}
		}
		return nil
	}
	switch spec.plan {
	case planCountStar:
		a.count += int64(len(survivors))
	case planCount:
		b := extractIntColumn(survivors, spec.operand.index)
		for i := 0; i < b.n; i++ {
			if i&255 == 0 {
				if err := meter.Checkpoint(); err != nil {
					return err
				}
			}
			if !b.nulls[i] {
				a.count++
			}
		}
	case planSumInt:
		b := extractIntColumn(survivors, spec.operand.index)
		for i := 0; i < b.n; i++ {
			if i&255 == 0 {
				if err := meter.Checkpoint(); err != nil {
					return err
				}
			}
			if b.nulls[i] {
				continue
			}
			// The identical i64 overflow trap (22003) as the scalar SUM fold, at the same running
			// point in scan order — so an overflow raises byte-identically (SUM over i16/i32 into i64
			// is effectively unreachable in practice, but the trap is preserved for correctness).
			s := a.sumInt + b.ints[i]
			if (b.ints[i] > 0 && s < a.sumInt) || (b.ints[i] < 0 && s > a.sumInt) {
				return overflowErr(scalarInt64)
			}
			a.sumInt = s
			a.seen = true
		}
	case planSumFloat32, planSumFloat64, planAvgFloat32, planAvgFloat64:
		// Preserve scan order and per-add rounding, as in the packed leaf fold.
		idx := spec.operand.index
		for i := range survivors {
			if i&255 == 0 {
				if err := meter.Checkpoint(); err != nil {
					return err
				}
			}
			v := survivors[i][idx]
			if v.kind != ValNull {
				a.floatSum.add(v)
			}
		}
	case planMin, planMax:
		idx := spec.operand.index
		for i := range survivors {
			if i&255 == 0 {
				if err := meter.Checkpoint(); err != nil {
					return err
				}
			}
			v := survivors[i][idx]
			if v.kind == ValNull {
				continue
			}
			if !a.hasCur {
				a.cur, a.hasCur = v, true
				continue
			}
			// A text MIN/MAX under a collation compares sort keys, exactly like acc.fold
			// (spec/design/collation.md §1), and is metered as acc.fold meters it.
			if err := minMaxCompareCharge(a.collation, a.cur, v, meter); err != nil {
				return err
			}
			c, err := collatedOrValueCmp(a.collation, a.cur, v)
			if err != nil {
				return err
			}
			keepCur := (spec.plan == planMin && c <= 0) || (spec.plan == planMax && c >= 0)
			if !keepCur {
				a.cur = v
			}
		}
	case planSumDecimal, planAvg:
		// The decimal folds run through the shared acc.fold, in scan order, so their running-sum
		// decimal_work is charged exactly as the scalar fold charges it (cost.md §3).
		idx := spec.operand.index
		for i := range survivors {
			if i&255 == 0 {
				if err := meter.Checkpoint(); err != nil {
					return err
				}
			}
			if err := a.fold(survivors[i][idx], meter); err != nil {
				return err
			}
		}
	default:
		panic("foldAggBatch: ineligible aggregate plan")
	}
	return nil
}

// ---- The bounded group table, its hand-over, and the lane's ceiling attempt ----

// The columnar aggregate lane's bounded group table and its hand-over to the spill structures
// (spec/design/memory.md §5.4, §6.6.1; packed-leaf.md §11 Track A5), and the lane's attempt under a
// cost ceiling (spec/design/cost.md §6.1). Mirrors the Rust core's blocking_spill.rs /
// access_encode.rs / exec_emit.rs: which lane a statement takes decides what it reserves under a
// query-memory budget, so the choice and every reservation here are cross-core contract.

// laneTooling is a session's aggregate-lane tooling, read by the tests: how many grouped columnar
// folds handed their group table over to the spill structures, how many attempts the lane made under
// a cost ceiling and how many of those fell back to the row path, and the switch that turns the
// attempt off so a test can compare it against the row path alone (cost.md §6.1). Per session, so
// parallel tests do not see each other's.
type laneTooling struct {
	// Per-session execution diagnostics, invisible to SQL and EXPLAIN.
	typed              executionPaths
	relations, readers uint64
	pipelineBatches    uint64
	relationsOff       bool
	handovers          uint64
	attempts           uint64
	fallbacks          uint64
	ceilingOff         bool
}

// laneTools returns the session's lane tooling (a throwaway for an engine built without a session).
func (db *engine) laneTools() *laneTooling {
	if db.session.lane == nil {
		return &laneTooling{}
	}
	return db.session.lane
}

// discardSafe reports whether evaluating e leaves nothing behind, so a lane attempt that evaluated it
// can be discarded and the statement run again on the row path (cost.md §6.1). A deliberate
// allowlist, identical in every core: columns, constants, parameters, the operators over them, and
// the calls of a built-in or host function, operator or cast whose registration is not volatile
// (builtin-registration.md §3.3 item 4) — nothing that reads entropy, the per-call clock or a
// sequence, runs a subquery or keeps per-node state. Anything else — a volatile call, a regex (its
// compile is charged once per node) — is not safe, and such a statement keeps the row path under a
// ceiling.
func discardSafe(e *rExpr) bool {
	if e == nil {
		return true
	}
	switch e.kind {
	case reColumn, reParam, reConstInt, reConstBool, reConstText, reConstDecimal, reConstFloat32,
		reConstFloat64, reConstTimestamp, reConstTimestamptz, reConstDate,
		reConstTime, reConstInterval, reConstNull, reConstEnum, reConstHost, reConstBpchar, reConstArray:
		return true
	case reNot, reCast, reNeg, reIsNull:
		return discardSafe(e.operand)
	case reAnd, reOr, reArith, reCompare, reDistinct, reLike:
		return discardSafe(e.lhs) && discardSafe(e.rhs)
	case reCase:
		for i := range e.caseArms {
			if !discardSafe(e.caseArms[i].cond) || !discardSafe(e.caseArms[i].result) {
				return false
			}
		}
		return discardSafe(e.caseEls)
	case reInList, reCoalesce, reGreatestLeast, reNullIf, reDateTrunc, reArray, reArrayFunc:
		if e.kind == reArray && e.nested {
			return false
		}
		if e.kind == reArrayFunc && e.afunc != afCardinality && e.afunc != afContains && e.afunc != afContainedBy && e.afunc != afOverlaps {
			return false
		}
		for _, a := range e.sargs {
			if !discardSafe(a) {
				return false
			}
		}
		return true
	case reScalarFunc, reHostFunc:
		// A built-in call, unless its resolved overload is volatile in the catalog (entropy, the
		// per-call clock, the sequence functions); a host function, operator or registered cast,
		// unless its function is declared volatile. now() and the other statement-clock reads are
		// stable: the clock is resolved once per statement and survives a discarded attempt. A
		// non-volatile host kernel may be called on rows of an attempt that is then discarded:
		// wasted host work, as the batch prefetch already allows (extensibility.md §4.2.1).
		if e.volatileCall || e.hostVolatile {
			return false
		}
		for _, a := range e.sargs {
			if !discardSafe(a) {
				return false
			}
		}
		return true
	case reDateClock:
		return true
	case reExtract, reDateConvert, reCasing:
		return discardSafe(e.operand)
	case reAtTimeZone:
		return discardSafe(e.lhs) && discardSafe(e.rhs)
	case reInValues:
		// A list whose values are key points of the left operand carries its subquery's bookkeeping
		// (the Rust core's FoldedPoints); any other folded list is plain values.
		return !e.elemExact && !e.elemPromoted && discardSafe(e.lhs)
	case reInitPlan:
		// An uncorrelated subquery not yet run, as its folded form would be: a discarded attempt
		// forgets that it ran (engine.attemptInits), which is safe only when running it left no effect.
		if !e.attemptSafe {
			return false
		}
		switch e.subKind {
		case sqScalar, sqArray, sqExists:
			return true
		case sqIn:
			return !e.elemExact && !e.elemPromoted && e.lhs != nil && discardSafe(e.lhs)
		}
		return false
	default:
		return false
	}
}

// callsHost reports whether e calls a host function, operator or registered cast anywhere.
func callsHost(e *rExpr) bool {
	if e == nil {
		return false
	}
	if e.kind == reHostFunc {
		return true
	}
	for c := range e.children {
		if callsHost(c) {
			return true
		}
	}
	return false
}

// hasExpressionOperand reports whether any of plan's aggregates folds an expression rather than a
// bare column. Such a lane run interleaves filter and operand evaluation where the row path filters
// every row first, so it is always an attempt the row path replaces on any error (cost.md §6.1).
func hasExpressionOperand(plan *selectPlan) bool {
	for i := range plan.aggSpecs {
		if op := plan.aggSpecs[i].operand; op != nil && op.kind != reColumn {
			return true
		}
	}
	return false
}

func hasAggregateFilter(specs []aggSpec) bool {
	for i := range specs {
		if specs[i].filter != nil {
			return true
		}
	}
	return false
}

// laneEvaluatesExpressions reports whether a lane run for plan evaluates an expression per survivor
// — an aggregate's expression operand or an expression grouping key. Such a run interleaves that
// evaluation with the filter where the row path filters every row first, so it is always an attempt
// the row path replaces on any error (cost.md §6.1).
func laneEvaluatesExpressions(plan *selectPlan) bool {
	return hasExpressionOperand(plan) || len(plan.groupExprs) != 0 || hasAggregateFilter(plan.aggSpecs)
}

// laneDiscardSafe reports whether every expression the aggregate lane evaluates for plan — its WHERE,
// its HAVING, and each ORDER BY expression over its groups — is safe to discard. (An expression key
// and expression operands are part of the lane's shape, which already requires them to be.)
func laneDiscardSafe(plan *selectPlan) bool {
	if !discardSafe(plan.filter) || !discardSafe(plan.having) {
		return false
	}
	for _, e := range plan.orderExprs {
		if !discardSafe(e) {
			return false
		}
	}
	return true
}

// boundedWholeAggregate reports whether plan is a whole-table aggregate over one page-backed base
// table: the columnar lane's whole-table fold holds constant state, so it keeps the lane where the
// bounded-spill lane would otherwise take the statement (memory.md §5.4).
func (db *engine) boundedWholeAggregate(plan *selectPlan) bool {
	if len(plan.rels) != 1 || len(plan.groupSets) != 1 || len(plan.groupSets[0].keyCols) != 0 {
		return false
	}
	return db.laneBaseRelPaged(plan)
}

// handoverGroupedAggregate reports whether the columnar lane may run grouped plan on a spill-capable
// host, handing its group table over to the spill structures when it outgrows work_mem or the
// query-memory account turns a reservation away (memory.md §5.4): one nonempty grouping set over
// one page-backed base table.
func (db *engine) handoverGroupedAggregate(plan *selectPlan) bool {
	if len(plan.rels) != 1 || len(plan.groupSets) != 1 || len(plan.groupSets[0].keyCols) == 0 {
		return false
	}
	return db.laneBaseRelPaged(plan)
}

func (db *engine) laneBaseRelPaged(plan *selectPlan) bool {
	rel := &plan.rels[0]
	if rel.srf != nil || rel.derived != nil || rel.cte != nil {
		return false
	}
	store := db.lkpStoreScoped(rel.db, rel.tableName)
	return store != nil && store.paging != nil
}

// On a spill-capable host a grouped fold must be able to hand its table
// over to spill. Both forms can sort the finalized groups (memory.md §5.4).
func (db *engine) aggregateLaneEligible(plan *selectPlan) bool {
	if !db.vectorizedAggEligible(plan) {
		return false
	}
	bounded := db.boundedBlockingEligible(plan)
	handover := db.handoverGroupedAggregate(plan)
	// An ORDER BY over the result is part of the shape in every form (memory.md §5.4): the bounded
	// form sorts through the bounded-spill lane's stage, the unbounded form as the eager lane does.
	return !bounded || db.boundedWholeAggregate(plan) || handover
}

// freshGroupState is a new group's state-map value, as blockingAggregate builds it: its creation
// ordinal, then each aggregate's packed fresh accumulator.
func freshGroupState(specs []aggSpec, ordinal int64, zone zoneRef) storedRow {
	state := make(storedRow, 0, 1+len(specs))
	state = append(state, IntValue(ordinal))
	for _, spec := range specs {
		state = append(state, CompositeValue(blockingAccRow(newAccFromSpec(spec, zone))))
	}
	return state
}

// laneGroupBaseBytes is what one group with a fixed-width (or NULL) key holds in a resident state map
// before any fold (memory.md §6.6): ENTRY + key + state.
func laneGroupBaseBytes(specs []aggSpec, zone zoneRef) int64 {
	return memMapEntryBytes([]Value{NullValue()}, freshGroupState(specs, 0, zone))
}

// accVariableBytes is the part of an accumulator's packed size that changes as it folds: a decimal
// sum's digit groups, a MIN/MAX's held value. Every other accumulator the lane folds packs to a fixed
// size.
func accVariableBytes(a *acc) int64 {
	switch a.plan {
	case planSumDecimal, planAvg:
		return a.sumDec.groupBytes()
	case planMin, planMax:
		if a.hasCur {
			return memPayloadBytes(a.cur)
		}
	}
	return 0
}

func (s *decimalSum) groupBytes() int64 {
	return memoryDecimalGroup * int64((s.precision()+3)/4)
}

// accIsVariable reports whether spec's accumulator has an accVariableBytes part.
func accIsVariable(spec *aggSpec) bool {
	switch spec.plan {
	case planSumDecimal, planAvg, planMin, planMax:
		return true
	}
	return false
}

// laneGroupSpill is the columnar grouped lane's group table once it has handed over: the spill
// executor's own structures, which spill by their own rule.
type laneGroupSpill struct {
	groups *stateMap // group key → [creation ordinal, packed accumulator…]
	keys   *rowSpool // the group keys in creation order — the emission order
}

// state returns key's state, creating the group (and recording its key for emission) when it is new.
func (s *laneGroupSpill) state(key []Value, specs []aggSpec, zone zoneRef) (storedRow, error) {
	state, ok, err := s.groups.get(key)
	if err != nil {
		return nil, err
	}
	if ok {
		return append(storedRow(nil), state...), nil
	}
	state = freshGroupState(specs, s.keys.count, zone)
	if err := s.keys.push(append(storedRow(nil), key...)); err != nil {
		return nil, err
	}
	return state, nil
}

// laneGroupSpillFold folds v into aggregate si of a loaded state.
func laneGroupSpillFold(state storedRow, si int, spec aggSpec, v Value, zone zoneRef, m *costMeter) error {
	if scratchAccPlan(spec) {
		var a acc
		blockingAccInto(&a, spec, *state[si+1].composite(), zone)
		if err := a.fold(v, m); err != nil {
			return err
		}
		state[si+1] = CompositeValue(blockingAccRow(&a))
		return nil
	}
	a := blockingAccFromRow(spec, *state[si+1].composite(), zone)
	if err := a.fold(v, m); err != nil {
		return err
	}
	state[si+1] = CompositeValue(blockingAccRow(a))
	return nil
}

// A single key stays inline. Only new tuples outlive the scan scratch.
type laneGroup struct {
	key   Value
	tuple []Value
	accs  []*acc
}

func newLaneGroup(keys []Value) laneGroup {
	if len(keys) == 1 {
		return laneGroup{key: keys[0]}
	}
	return laneGroup{tuple: append([]Value(nil), keys...)}
}

func (g *laneGroup) keys() []Value {
	if g.tuple != nil {
		return g.tuple
	}
	return []Value{g.key}
}

func keyPayload(keys []Value) int64 {
	var size int64
	for _, k := range keys {
		size += memPayloadBytes(k)
	}
	return size
}

func (g *laneGroup) payload() int64 {
	if g.tuple != nil {
		return keyPayload(g.tuple)
	}
	return memPayloadBytes(g.key)
}

// laneGroupHandover moves the lane's in-memory groups (in creation order) into the spill structures —
// exactly what blockingAggregate would hold after folding the same rows: each group's state is put in
// the map, then its key row is pushed to the key spool (memory.md §6.6.1).
func (db *engine) laneGroupHandover(groups []laneGroup, host *hostWindowGroups, own *blockingOwner) (*laneGroupSpill, error) {
	db.laneTools().handovers++
	spill := &laneGroupSpill{groups: own.stateMap(), keys: own.spool()}
	for ordinal := range groups {
		g := &groups[ordinal]
		accs := g.accs
		if host != nil {
			accs = host.restore(ordinal)
		}
		state := make(storedRow, 0, 1+len(accs))
		state = append(state, IntValue(int64(ordinal)))
		for _, a := range accs {
			state = append(state, CompositeValue(blockingAccRow(a)))
		}
		if err := spill.groups.put(g.keys(), state); err != nil {
			return nil, err
		}
		if err := spill.keys.push(g.keys()); err != nil {
			return nil, err
		}
	}
	return spill, nil
}

// laneGroupFinish finalizes a handed-over group table into its synthetic rows [keys…, agg…], in
// group-creation order, as a spool; the map and the key spool are discarded once it is filled.
func (db *engine) laneGroupFinish(spill *laneGroupSpill, specs []aggSpec, own *blockingOwner, m *costMeter) (*rowSpool, error) {
	zone := db.session.timeZone
	output := own.spool()
	m.Charge(spill.keys.count * costs.StateEntry)
	err := spill.keys.each(func(key storedRow) error {
		state, _, err := spill.groups.get(key)
		if err != nil {
			return err
		}
		out := make(storedRow, 0, len(key)+len(specs))
		out = append(out, key...)
		for si := range specs {
			v, err := blockingAccFromRow(specs[si], *state[si+1].composite(), zone).finalize(nil) // no host aggregate takes the columnar lane
			if err != nil {
				return err
			}
			out = append(out, v)
		}
		return output.push(out)
	})
	if err != nil {
		return nil, err
	}
	spill.keys.close()
	spill.groups.close()
	return output, nil
}

// Direct scans can also retain class values in the ordinary group index.
// Inline producers keep the narrower groupLaneResult contract.
func directHostGroupKey(h *hostTypeEntry) bool {
	if h == nil || h.kind != hostKindClass {
		return false
	}
	switch h.class() {
	case layoutBool, layoutFloat32, layoutFloat64, layoutDecimal:
		return true
	case layoutBytes, layoutVarbytes:
		return h.stringInput == nil
	}
	return false
}

func directGroupLaneResult(t resolvedType) bool {
	return groupLaneResult(t) || t.kind == rtHost && directHostGroupKey(t.host)
}

func groupLaneResult(t resolvedType) bool {
	switch t.kind {
	case rtBool, rtFloat32, rtFloat64, rtText, rtDecimal:
		return true
	case rtInt:
		return t.intTy.classInteger()
	case rtHost:
		return t.host.isIntClass()
	}
	return false
}
