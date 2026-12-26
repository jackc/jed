package jed

import (
	"fmt"
	"math"
	"strconv"
	"unicode/utf8"
)

// Result emission and post-scan projection (the back half of SELECT execution). This file holds the
// emitter (the projection/GROUP BY/HAVING/DISTINCT/window/ORDER BY driver) and execSelectEmit that
// builds it, uncorrelated-subquery folding (foldUncorrelatedIn*), the outer-reference / touched-column
// analysis used to decide correlation, and GROUPING SETS / ROLLUP / CUBE expansion plus IN/quantified
// membership and the DISTINCT row key. Row production (scans, joins, sort) is in exec_scan.go.

// emitMode is how a bufferedCursor / drainEager emits an emitter's rows (spec/design/streaming.md §4).
type emitMode int

const (
	// emitProject: the buffer rows are unprojected — emission evaluates the projection list (charging
	// its operator_evals) plus row_produced per windowed row.
	emitProject  emitMode = iota
	emitPipeline          // pull through a single inline relation
	emitTyped             // project on demand from a reader of immutable numeric batches
	// emitIdentity: the buffer rows are already the projected output (the DISTINCT dedup projected
	// them up front — the §3 asymmetry), so emission charges only row_produced per windowed row.
	emitIdentity
	// emitFinal: the rows are a fully-formed result (the special input-streaming paths already
	// projected AND charged them) — emission hands them out with no further charge.
	emitFinal
	// emitSorted: the streaming external sort's output, yielded LAZILY from the `sorted` pull iterator
	// (positioned past the OFFSET) — emission pulls the next sorted row, charges row_produced, and
	// evaluates the projection list per windowed row, [0, end). So the output slice is never built and a
	// caller's early exit skips the projection (and row_produced) of the rows it never pulls
	// (streaming.md §4/§7).
	emitSorted
	// emitColumnar: the columnar projection fast path (batch.go projectColumnar, packed-leaf.md §11
	// Tracks A2–A4). A typed destination already holds the gathered rows and
	// execRelation only drives their charges. For ordinary output,
	// `cols` holds the pre-gathered dense per-column lanes of the surviving records and
	// `projCols` the projection's column indices into them; emission builds output row j as
	// [cols[projCols[0]][j], …] — a bare-column projection with no full-width storedRow, charging
	// row_produced per windowed row exactly like emitProject (a bare column ref evaluates to row[index]
	// with zero operator_eval, so the lane read is cost-identical). Lazy like emitProject: a caller's
	// early exit skips the row_produced of the rows it never pulls.
	emitColumnar
)

// emitter describes how a selectPlan's output rows are emitted (spec/design/streaming.md §4, S4): a
// SELECT runs its blocking part (scan/join/WHERE/window/sort/GROUP BY/DISTINCT) into a buffer, then
// emits a row at a time. execSelectEmit returns this so the emission can be driven EAGERLY (the
// materialized drive — execSelectPlan's drainEager builds a slice) or LAZILY (the queryValues drive —
// bufferedCursor yields it row by row, bounding output memory and short-circuiting a caller's early
// exit). Both drives charge the identical units at the identical sites (streaming.md §6).
//   - emitProject: `src` holds the UNPROJECTED rows, windowed to [start, end) — emission evaluates the
//     projection list (charging its operator_evals) + row_produced per row.
//   - emitIdentity: `final` holds the already-projected rows (the DISTINCT dedup projected them up
//     front — the §3 asymmetry), windowed to [start, end) — emission charges only row_produced.
//   - emitFinal: `final` is a fully-formed result (the special input-streaming paths already projected
//     AND charged it) — emission hands it out with no further charge.
//   - emitSorted: `sorted` is the streaming-sort output pull iterator (positioned past the OFFSET),
//     [0, end) windowed — emission pulls + projects + charges row_produced per row (streaming.md §4/§7).
//   - emitColumnar: `cols` are the dense per-column lanes and `projCols` the projection's column indices
//     into them, [start, end) windowed — emission gathers output row j from the lanes (a bare-column
//     projection, no full-width row) and charges row_produced per row (packed-leaf.md §11 Tracks
//     A2–A4).
type emitter struct {
	pipeline   *inlinePipeline
	typed      *typedProjection
	precharged bool         // the limited join projection accrued during blocking work
	identity   bool         // projected stream or a typed DISTINCT buffer transferring its rows
	src        []storedRow  // emitProject: unprojected rows
	final      [][]Value    // emitIdentity / emitFinal: already-projected rows
	sorted     *sortedRows  // emitSorted: the streaming-sort output pull iterator (positioned past OFFSET)
	cols       [][]Value    // emitColumnar: the dense per-column lanes (indexed by table ordinal)
	projCols   []int        // emitColumnar: projection column indices into cols (one per output column)
	colCharge  *stateCharge // emitColumnar: the gathered lanes' query-memory charge (memory.md §6.5), returned when emission completes
	start      int64
	end        int64
	mode       emitMode
}

// A direct join projection skips the evaluator but still owes its
// entry guard after row_produced. DISTINCT already projected its keys.
func (em *emitter) chargeSortedRow(p *selectPlan, m *costMeter) error {
	if err := m.Step(); err != nil {
		return err
	}
	m.Charge(costs.RowProduced)
	if em.identity && !p.distinct {
		return m.Guard()
	}
	return nil
}

func logicalJoinRowWidth(plan *selectPlan) int {
	if len(plan.rels) == 0 {
		return 0
	}
	last := plan.rels[len(plan.rels)-1]
	return last.offset + last.colCount
}

func placePhysicalRelationRow(plan *selectPlan, ordinal int, row storedRow) storedRow {
	out := make(storedRow, logicalJoinRowWidth(plan))
	for i := range out {
		out[i] = NullValue()
	}
	copy(out[plan.rels[ordinal].offset:], row)
	return out
}

func combinePhysicalRelationRows(plan *selectPlan, outerOrdinal int, outer storedRow, innerOrdinal int, inner storedRow) storedRow {
	out := placePhysicalRelationRow(plan, outerOrdinal, outer)
	copy(out[plan.rels[innerOrdinal].offset:], inner)
	return out
}

// execCostedTwoRelationJoin executes P7's selected physical orientation while placing every local
// row back into its original logical slot interval before expression evaluation.
func (db *engine) execCostedTwoRelationJoin(plan *selectPlan, env *evalEnv, meter *costMeter, params []Value, outerStack []storedRow, materialized [][]storedRow, relWork []int64) ([]storedRow, error) {
	outerOrdinal := physicalRelOrdinal(plan, 0)
	innerOrdinal := physicalRelOrdinal(plan, 1)
	outerRows := materialized[outerOrdinal]
	innerINL := plan.phys.relINLBounds[innerOrdinal] != nil
	innerRows := materialized[innerOrdinal]
	on := plan.joinOn(0)

	var table *hashJoinTable
	var err error
	if plan.phys.hashJoin != nil {
		table, err = newHashJoinTable(
			plan.phys.hashJoin,
			plan.rels[innerOrdinal].offset,
			plan.rels[outerOrdinal].offset,
			innerRows,
			meter,
		)
		if err != nil {
			return nil, err
		}
		defer table.release() // the join phase completed (memory.md §6.2)
	}

	mask := plan.memoryMask(meter)
	db.paths.join(table != nil, innerINL, int64(len(outerRows)))
	var out []storedRow
	for _, outerRow := range outerRows {
		candidates := innerRows
		if innerINL {
			outerLogical := placePhysicalRelationRow(plan, outerOrdinal, outerRow)
			before := meter.Accrued
			candidates, err = db.materializeRel(plan, innerOrdinal, params, outerStack, outerLogical, env.rng, env.ctes, meter)
			if err != nil {
				return nil, err
			}
			relWork[innerOrdinal] += meter.Accrued - before
		} else if table != nil {
			candidates, err = table.probe(plan.phys.hashJoin, outerRow, meter)
			if err != nil {
				return nil, err
			}
		}
		for _, innerRow := range candidates {
			if err := meter.joinCandidate(!innerINL && table == nil); err != nil {
				return nil, err
			}
			combined := combinePhysicalRelationRows(plan, outerOrdinal, outerRow, innerOrdinal, innerRow)
			if on != nil {
				v, err := on.evalFilter(combined, env, meter)
				if err != nil {
					return nil, err
				}
				if !v {
					continue
				}
			}
			if err := meter.admitRowMasked(combined, mask); err != nil {
				return nil, err
			}
			out = append(out, combined)
		}
		// A per-outer-row INL re-materialization is consumed (memory.md §5.3).
		if innerINL {
			releaseRowsMasked(meter, candidates, plan.relMasks[innerOrdinal])
		}
	}
	return out, nil
}

func physicalStepKind(plan *selectPlan, step physicalJoinStep) joinKind {
	kind := joinCross
	if len(step.onIndices) > 0 {
		kind = joinInner
	}
	for _, onIndex := range step.onIndices {
		if candidate := plan.joins[onIndex].kind; candidate == joinLeft || candidate == joinRight || candidate == joinFull {
			kind = candidate
		}
	}
	return kind
}

func (db *engine) execCostedNWayJoin(plan *selectPlan, env *evalEnv, meter *costMeter, params []Value, outerStack []storedRow, materialized [][]storedRow, relWork []int64, stepCount int) ([]storedRow, error) {
	driver := plan.phys.relationOrder[0]
	mask := plan.memoryMask(meter)
	running := make([]storedRow, len(materialized[driver]))
	for i, row := range materialized[driver] {
		running[i] = placePhysicalRelationRow(plan, driver, row)
		if err := meter.admitRowMasked(running[i], mask); err != nil {
			return nil, err
		}
	}
	for position := 0; position < stepCount; position++ {
		step := plan.phys.joinSteps[position]
		inner := plan.phys.relationOrder[position+1]
		innerRows := materialized[inner]
		stepKind := physicalStepKind(plan, step)
		emitLeft := stepKind == joinLeft || stepKind == joinFull
		emitRight := stepKind == joinRight || stepKind == joinFull
		var table *hashJoinTable
		var err error
		if step.hashJoin != nil {
			table, err = newHashJoinTable(step.hashJoin, plan.rels[inner].offset, 0, innerRows, meter)
			if err != nil {
				return nil, err
			}
		}
		var next []storedRow
		rightMatched := make([]bool, len(innerRows))
		for _, left := range running {
			candidates := innerRows
			if plan.phys.relINLBounds[inner] != nil {
				before := meter.Accrued
				candidates, err = db.materializeRel(plan, inner, params, outerStack, left, env.rng, env.ctes, meter)
				if err != nil {
					return nil, err
				}
				relWork[inner] += meter.Accrued - before
			} else if plan.rels[inner].lateral {
				lateralOuter := append(append([]storedRow(nil), outerStack...), left)
				before := meter.Accrued
				candidates, err = db.materializeRel(plan, inner, params, lateralOuter, nil, env.rng, env.ctes, meter)
				if err != nil {
					return nil, err
				}
				relWork[inner] += meter.Accrued - before
			} else if table != nil {
				candidates, err = table.probe(step.hashJoin, left, meter)
				if err != nil {
					return nil, err
				}
			}
			leftMatched := false
			for ri, right := range candidates {
				if err := meter.joinCandidate(table == nil && plan.phys.relINLBounds[inner] == nil); err != nil {
					return nil, err
				}
				combined := append(storedRow(nil), left...)
				copy(combined[plan.rels[inner].offset:], right)
				keep := true
				for _, onIndex := range step.onIndices {
					predicate := plan.joinOn(onIndex)
					if predicate == nil {
						continue
					}
					v, err := predicate.evalFilter(combined, env, meter)
					if err != nil {
						return nil, err
					}
					if !v {
						keep = false
						break
					}
				}
				if keep {
					if err := meter.admitRowMasked(combined, mask); err != nil {
						return nil, err
					}
					next = append(next, combined)
					leftMatched = true
					if emitRight {
						rightMatched[ri] = true
					}
				}
			}
			if emitLeft && !leftMatched {
				if err := meter.admitRowMasked(left, mask); err != nil {
					return nil, err
				}
				next = append(next, append(storedRow(nil), left...))
			}
			// A per-left-row INL / LATERAL re-materialization is consumed (memory.md §5.3).
			if plan.phys.relINLBounds[inner] != nil || plan.rels[inner].lateral {
				releaseRowsMasked(meter, candidates, plan.relMasks[inner])
			}
		}
		if emitRight {
			for ri, right := range innerRows {
				if !rightMatched[ri] {
					combined := placePhysicalRelationRow(plan, inner, right)
					if err := meter.admitRowMasked(combined, mask); err != nil {
						return nil, err
					}
					next = append(next, combined)
				}
			}
		}
		// The step's input rows are consumed once its output is built (memory.md §5.3), and with them
		// the step's hash table (§6.2).
		releaseRowsMasked(meter, running, mask)
		table.release()
		running = next
		db.explainActual.joinStep(plan, position, step.hashJoin != nil, int64(len(next)), meter.Accrued, relWork)
	}
	return running, nil
}

// drainEager builds the full output slice from the emitter — the materialized drive
// (spec/design/streaming.md §4). The lazy queryValues drive (bufferedCursor) emits the same rows one at
// a time instead; both charge the identical units in the identical order, so totals agree (§6).
func (em emitter) drainEager(db *engine, plan *selectPlan, outer []storedRow, params []Value, ctes cteCtx, rng *stmtRng, meter *costMeter) ([][]Value, error) {
	switch em.mode {
	case emitPipeline:
		return em.pipeline.drain(nil)
	case emitTyped:
		// Eager DISTINCT already paid for the complete projected buffer.
		// Re-admit only the window, without a second live copy.
		if em.identity {
			em.typed.release(meter)
		}
		defer em.typed.release(meter)
		out := make([][]Value, 0, em.end)
		for range em.end {
			row, err := em.typed.next(meter, nil)
			if err != nil {
				return nil, err
			}
			if err := meter.admitRow(row); err != nil {
				return nil, err
			}
			out = append(out, row)
		}
		return out, nil
	case emitFinal:
		return em.final, nil
	case emitSorted:
		// The streaming sort's lazy output: pull every windowed row from the `sorted` iterator,
		// charging row_produced + the projection per row — exactly the eager window loop
		// execStreamingSort ran before its output went lazy (streaming.md §4/§7).
		defer em.sorted.close() // a LIMIT/error may stop the merge early — release any undrained runs
		env := &evalEnv{exec: db, params: params, outer: outer, rng: rng, ctes: ctes}
		// An eligible host call in the projection reads the sorted output ahead into a window and
		// replays it row by row (extensibility.md §4.2.1): the pull is unmetered and the sort's charge
		// is returned only at close, so no charge moves.
		var ra *readAhead
		projectEnv := env
		if !em.precharged && !em.identity {
			if ra = newReadAhead(nil, plan.projections, db.session.env.hosts); ra != nil {
				pe := *env
				pe.hostBatch = ra.project
				projectEnv = &pe
			}
		}
		// A streamed set-returning call's window is unbounded without a LIMIT (no size hint).
		capHint := em.end
		if capHint == math.MaxInt64 {
			capHint = 0
		}
		out := make([][]Value, 0, capHint)
		for i := int64(0); i < em.end; i++ {
			var row storedRow
			var ok bool
			var err error
			at := -1
			if ra != nil {
				window := readAheadCap(meter, costs.RowProduced, em.end-i, true)
				if at, ok, err = ra.next(window, em.sorted.next); ok {
					row = ra.rows[at]
				}
			} else {
				row, ok, err = em.sorted.next()
			}
			if err != nil {
				return nil, err
			}
			if !ok {
				break
			}
			// Spool / sorter residency is operator state; the collected result is a row buffer
			// (memory.md §5.1).
			if em.precharged {
				if err := meter.admitRow(row); err != nil {
					return nil, err
				}
				out = append(out, row)
				continue
			}
			if err := em.chargeSortedRow(plan, meter); err != nil {
				return nil, err
			}
			if em.identity {
				if err := meter.admitRow(row); err != nil {
					return nil, err
				}
				out = append(out, row)
				continue
			}
			if at >= 0 {
				ra.setRow(ra.project, at, env, meter)
			}
			projected := make([]Value, len(plan.projections))
			for j, p := range plan.projections {
				v, perr := p.eval(row, projectEnv, meter)
				if perr != nil {
					return nil, perr
				}
				projected[j] = v
			}
			if err := meter.admitRow(projected); err != nil {
				return nil, err
			}
			out = append(out, projected)
		}
		return out, nil
	case emitIdentity:
		// Rows outside the LIMIT/OFFSET window are discarded; the windowed rows transfer into the
		// result (memory.md §5.2/§5.3).
		releaseRows(meter, em.final[:em.start])
		releaseRows(meter, em.final[em.end:])
		out := make([][]Value, 0, em.end-em.start)
		for _, row := range em.final[em.start:em.end] {
			if err := meter.Step(); err != nil { // enforce the cost ceiling per produced row (CLAUDE.md §13)
				return nil, err
			}
			meter.Charge(costs.RowProduced)
			out = append(out, row)
		}
		return out, nil
	case emitColumnar:
		// Columnar projection (packed-leaf.md §11 Tracks A2–A4): gather each windowed output row from the
		// dense lanes of the surviving records — a bare-column projection with no full-width row —
		// charging row_produced per row, exactly the emitProject drive over a bare-column projection
		// (whose p.eval is a zero-cost slot read).
		out := make([][]Value, 0, em.end-em.start)
		for j := em.start; j < em.end; j++ {
			if err := meter.Step(); err != nil { // enforce the cost ceiling per produced row (CLAUDE.md §13)
				return nil, err
			}
			meter.Charge(costs.RowProduced)
			// The row path evaluates each bare-column projection here, whose evaluator entry guards
			// the ceiling after the row's charge; this emission must stop at the same row (cost.md
			// §6.1). A no-op with no ceiling.
			if err := meter.Guard(); err != nil {
				return nil, err
			}
			projected := make([]Value, len(em.projCols))
			for k, c := range em.projCols {
				projected[k] = em.cols[c][j]
			}
			if err := meter.admitRow(projected); err != nil {
				return nil, err
			}
			out = append(out, projected)
		}
		// An eager consumer retains the rows assembled from column lanes.
		db.paths.add("project/row", int64(len(out)), int64(len(out)), 0)
		em.colCharge.releaseAll() // the emission completed (memory.md §6.5)
		return out, nil
	default: // emitProject
		env := &evalEnv{exec: db, params: params, outer: outer, rng: rng, ctes: ctes}
		// Host calls in the projection prefetch a chunk at a time and replay row by row
		// (extensibility.md §4.2.1).
		env.hostBatch = newHostBatch(plan.projections, db.session.env.hosts)
		out := make([][]Value, 0, em.end-em.start)
		for ri := int(em.start); ri < int(em.end); ri++ {
			row := em.src[ri]
			if err := meter.Step(); err != nil { // enforce the cost ceiling per produced row (CLAUDE.md §13)
				return nil, err
			}
			meter.Charge(costs.RowProduced)
			if env.hostBatch != nil {
				env.hostBatch.setRow(ri, em.src, int(em.end), env, meter)
			}
			projected := make([]Value, len(plan.projections))
			for i, p := range plan.projections {
				v, perr := p.eval(row, env, meter)
				if perr != nil {
					return nil, perr
				}
				projected[i] = v
			}
			if err := meter.admitRow(projected); err != nil {
				return nil, err
			}
			out = append(out, projected)
		}
		// The projecting drive consumed its source buffer: pre-projection rows under the touched
		// mask, or an aggregate's group rows (memory.md §5.3).
		var mask []bool
		if !plan.isAgg {
			mask = plan.memoryMask(meter)
		}
		releaseRowsMasked(meter, em.src, mask)
		return out, nil
	}
}

// execSelectEmit runs a selectPlan's blocking part and returns an emitter describing how to emit its
// output rows (spec/design/streaming.md §4, S4): the scan / join / WHERE / window / ORDER BY / GROUP
// BY / DISTINCT all run here (charging their cost into meter), producing either a windowed buffer
// (projected lazily on emission) or, for the special input-streaming paths, a fully-formed result. The
// caller drives the emission — eagerly (execSelectPlan, the materialized Execute path) or lazily
// (bufferedCursor, the Query path). The shared rng threads the per-statement entropy through both the
// blocking part and the (possibly deferred) projection (streaming.md §6).
func (db *engine) execSelectEmit(plan *selectPlan, outer []storedRow, params []Value, ctes cteCtx, rng *stmtRng, meter *costMeter, dest *typedRelation) (emitter, error) {
	db.explainActual.startSelect(plan)
	// A deferred body's key-bound uncorrelated subqueries run as its block is set up, before any scan
	// opens (cost.md §3 "Subqueries").
	if err := db.runBlockBoundInits(plan, params, ctes, meter); err != nil {
		return emitter{}, err
	}
	env := &evalEnv{exec: db, params: params, outer: outer, rng: rng, ctes: ctes}
	// A WHERE contradiction (planner.md §3.1) skips every scan lane: the eager pipeline below runs
	// over an empty FROM (materializeRel reads nothing), so aggregates still see their empty input.
	fast := !plan.whereContradiction()
	if fast && plan.isAgg && len(plan.rels) == 2 {
		if col, ok := db.unnestAggregateColumn(plan); ok {
			return db.aggregateUnnest(plan, col, env, meter)
		}
	}
	if fast && len(plan.phys.relBounds) == 1 {
		if b := plan.phys.relBounds[0]; b != nil && b.index != nil && (b.index.countOnly || b.index.sumColumn != nil) && exactEndpoints(b.index, env) {
			return db.execIndexAggregate(plan, b.index, env, meter)
		}
	}
	if pipe, err := db.openPipeline(plan, env, meter); err != nil || pipe != nil {
		if err != nil {
			return emitter{}, err
		}
		if plan.isAgg {
			return pipe.aggregate()
		}
		return emitter{mode: emitPipeline, pipeline: pipe}, nil
	}
	if fast && plan.phys.nearest != nil {
		return db.execGistNearest(plan, env, meter)
	}
	// A set-returning host call alone in FROM streams (host_srf.go): its kernel is pulled only as far
	// as the WHERE, OFFSET and LIMIT need.
	if fast && hostSetStreamEligible(plan) {
		return db.execHostSetStream(plan, env, meter)
	}
	// Vectorized single-table aggregate (batch.go, the PAX/vectorization program's executor track): a
	// SUM/COUNT/MIN/MAX/AVG with no DISTINCT / FILTER / window, either whole-table or grouped by a
	// single integer column or expression (with any HAVING), folds columnar / int64-bucketed instead
	// of the row-at-a-time group machinery below. Results and accrued cost are byte-identical either
	// way (the conformance corpus proves both). Which statements take it is contract (memory.md §5.4):
	// it decides what a statement reserves. Ineligible ⇒ this is skipped and the general aggregate
	// branch runs unchanged.
	lane := fast && db.aggregateLaneEligible(plan)
	// A run that folds an expression or groups by one is always an attempt (below): it interleaves
	// filter and expression evaluation where the row path filters every row first.
	exprOps := lane && laneEvaluatesExpressions(plan)
	if lane && !exprOps && meter.canBatchCosts() {
		return db.execVectorizedAgg(plan, outer, params, ctes, rng, meter)
	}
	// An ordinary SQL trap can require row-order evaluation. A cost
	// failure settles the batch and ends the statement (cost.md §6.1).
	if lane && !db.laneTools().ceilingOff && meter.Guard() == nil && laneDiscardSafe(plan) {
		mark := meter.mark()
		profile := db.explainActual.mark()
		db.beginAttemptInits()
		em, err := db.execVectorizedAgg(plan, outer, params, ctes, rng, meter)
		if executionStopped(err) {
			db.endAttemptInits(false)
			db.laneTools().attempts++
			return emitter{}, err
		}
		accepted := err == nil
		db.endAttemptInits(accepted)
		db.laneTools().attempts++
		if accepted {
			return em, nil
		}
		db.paths.fallback(len(plan.groupKeys) != 0)
		db.laneTools().fallbacks++
		// Discard what the attempt produced (its scratch file and charges) before the rewind.
		if em.sorted != nil {
			em.sorted.close()
		}
		meter.rewind(mark)
		if profile != nil {
			*db.explainActual = *profile
		}
	}
	if fast && db.boundedBlockingEligible(plan) {
		return db.execBoundedBlocking(plan, env, meter)
	}

	// Columnar projection fast path (batch.go, packed-leaf.md §11 Track A2/A3): a bare-column projection
	// over a single-table full/PK-bounded scan with no ORDER BY / LIMIT / OFFSET / blocking operator
	// gathers only its touched columns into dense lanes and emits from them — never the full-width
	// storedRow the materialize path below allocates per record (the allocation dividend on a wide table).
	// A WHERE predicate (A3) is applied over the lanes into a selection vector rather than forcing the row
	// path. Under a cost ceiling it runs as an attempt (below). Gated to file-backed stores
	// (projectColumnar declines otherwise, falling through to the identical-cost row path).
	// Cost-neutral by construction.
	if fast && meter.canBatchCosts() && db.vectorizedProjectEligible(plan) {
		em, ok, err := db.projectColumnar(plan, env, meter, dest)
		if err != nil {
			return emitter{}, err
		}
		if ok {
			return em, nil
		}
	}
	// Under a cost ceiling the gather is an attempt, exactly as the aggregate lane's is (cost.md
	// §6.1): the row path here is the eager materialize below, which also scans and filters everything
	// before it emits, so the two differ only in how they accrue on the way.
	if fast && !meter.canBatchCosts() && db.vectorizedProjectEligible(plan) &&
		!db.laneTools().ceilingOff && meter.Guard() == nil && discardSafe(plan.filter) {
		mark := meter.mark()
		// The cached root publishes a single checkpoint after the gather
		// succeeds. Other plans may have nested observations to rewind.
		var profile *actualCostProfile
		if p := db.explainActual; p != nil && p.cachedRoot != plan {
			profile = p.mark()
		}
		db.beginAttemptInits()
		em, ok, err := db.projectColumnar(plan, env, meter, dest)
		if executionStopped(err) {
			db.endAttemptInits(false)
			db.laneTools().attempts++
			return emitter{}, err
		}
		accepted := err == nil && ok
		db.endAttemptInits(accepted)
		if err != nil || ok { // a declined gather (no error, not ok) is no attempt
			db.laneTools().attempts++
			if !accepted {
				db.laneTools().fallbacks++
			}
		}
		if accepted {
			return em, nil
		}
		// Drop any provisional output before the ordinary scan reuses dest.
		db.paths.add("fallback/project", -1, -1, -1)
		if dest != nil {
			*dest = typedRelation{types: dest.types}
		}
		meter.rewind(mark)
		if profile != nil {
			*db.explainActual = *profile
		}
	}

	// Bounded streaming scan (spec/design/cost.md §3): a single-table query whose chosen access path
	// supplies its observable order stops row fetch/filter/project work at the LIMIT window. This
	// covers PK and compatible ordered-index intervals plus GIN/GiST candidate sets (whose gather
	// remains complete).
	// A set-returning relation is generated, not scanned — it takes the eager path
	// (functions.md §10); the streaming reader assumes a table store.
	// A pkOrdered DISTINCT streams too: the dedup runs in scan order (the sort elided), so it
	// short-circuits a top-N like the non-DISTINCT case. A no-ORDER-BY DISTINCT keeps the eager path.
	if fast && streamingScanEligible(plan) {
		res, err := db.execStreamingScan(plan, env, meter, params, dest)
		if err != nil {
			return emitter{}, err
		}
		return emitter{final: res.rows, mode: emitFinal}, nil
	}

	// Streaming secondary-index-order scan (cost.md §3 "secondary-index order"): compatible bounded
	// plans were caught above, so this fallback handles the no-bound LIMIT shape. Walk the ordering
	// index + point-lookup; the eager sort is elided.
	if fast && plan.phys.indexOrder != nil {
		res, err := db.execIndexOrderScan(plan, plan.phys.indexOrder, env, meter)
		if err != nil {
			return emitter{}, err
		}
		return emitter{final: res.rows, mode: emitFinal}, nil
	}

	// Streaming external sort (spec/design/spill.md §5): a single-table, no-join, non-aggregate,
	// non-DISTINCT query with an ORDER BY the scan does NOT already satisfy (!plan.pkOrdered — caught
	// above) streams scan→filter→sorter, so the input is never materialized in the executor heap and
	// the sort spills sorted runs to disk under workMem (file-backed databases). DISTINCT/aggregate/
	// join take the eager path below, and an incompatible index bound does not stream through this
	// sorter. Results + cost are identical to the eager sort (the sort is unmetered —
	// cost.md §3; spill.md §6).
	if fast && len(plan.order) > 0 && !plan.phys.pkOrdered && len(plan.orderExprs) == 0 && len(plan.rels) == 1 && len(plan.joins) == 0 &&
		!plan.isAgg && !plan.hasWindow && !plan.distinct && plan.distinctOn == 0 &&
		!plan.phys.relBounds[0].needsEagerScan() &&
		plan.rels[0].srf == nil &&
		// A CTE reference takes the eager path (cte.md §5).
		plan.rels[0].cte == nil &&
		// A derived table takes the eager path (grammar.md §42).
		plan.rels[0].derived == nil {
		// The streaming sort yields its output LAZILY (streaming.md §4/§7) — execStreamingSort runs the
		// scan + sort + OFFSET skip and returns an emitSorted emitter over the `sorted` pull iterator;
		// the window's row_produced + projection is charged by the emitter drive.
		return db.execStreamingSort(plan, env, meter, params)
	}

	// Streaming two-table join (cost.md §3 "JOIN"): the planner set joinPkOrdered only for a two-table
	// INNER/CROSS join whose ORDER BY the OUTER relation's PK scan order satisfies, with a LIMIT. The
	// join drives/probes the outer in PK order so the output is already ordered — the sort is elided
	// and the loop short-circuits a top-N.
	if fast && plan.phys.joinPkOrdered {
		var res selectResult
		var err error
		if len(plan.rels) >= 3 && len(plan.phys.joinSteps)+1 == len(plan.rels) {
			res, err = db.execStreamingNWayJoin(plan, env, meter, params, outer, env.rng)
		} else {
			res, err = db.execStreamingJoin(plan, env, meter, params, outer, env.rng)
		}
		if err != nil {
			return emitter{}, err
		}
		return emitter{final: res.rows, mode: emitFinal}, nil
	}

	// Windowed top-N (spec/design/window.md §5.2, cost.md §3): a plain window query whose LIMIT is
	// answerable from the first OFFSET+LIMIT PK-scan rows (a backward window over the PK-ordered scan)
	// scans only that prefix instead of the whole table — the window analog of the streaming LIMIT
	// short-circuit. Ineligible window queries fall through to the eager whole-table materialize below.
	if fast && db.windowTopNEligible(plan) {
		return db.execWindowTopN(plan, env, meter, params)
	}

	// Materialize each relation once, in primary-key order (base tables drain a scanSource — the
	// page_read block + per-row storage_row_read accrue inside next(), cost.md §3). The nested loop
	// re-reads from these in-memory buffers, which are not stores and charge nothing. A CORRELATED
	// LATERAL relation (§44) depends on the left-hand row, so it cannot be materialized up front — a
	// placeholder (nil) holds its slot and the join loop re-materializes it per combined left row.
	// An INDEX-NESTED-LOOP relation (cost.md §3 "JOIN") likewise depends on the left-hand row (its
	// bound seeks per outer row), so it is not materialized up front either — a placeholder (nil)
	// holds its slot and the join loop re-materializes it per left row.
	var nativeScanCost int64
	var native *typedReader
	if len(plan.rels) == 1 && (plan.distinct || plan.rels[0].cte != nil || plan.rels[0].derived != nil || directCountDistinct(plan) || len(plan.groupKeys) > 0) {
		var err error
		native, err = db.readTyped(plan, env, meter)
		if err != nil {
			return emitter{}, err
		}
		if native != nil {
			nativeScanCost = meter.Accrued
			if !plan.isAgg && selectActualRootNode(plan) != selectActualRelNode(plan.rels[0]) {
				db.explainActual.record(selectActualRelNode(plan.rels[0]), nativeScanCost)
			}
			if err := native.selectRows(meter); err != nil {
				return emitter{}, err
			}
			native.releaseRejected(meter)
			if plan.filter != nil {
				db.explainActual.output("Filter", int64(native.count))
			}
			if !plan.isAgg && plan.filter != nil && selectActualRootNode(plan) != "Filter" {
				db.explainActual.recordMeter("Filter", meter.Accrued)
			}
			if plan.hasWindow {
				return native.rowNumber(meter)
			}
			if plan.distinct {
				return native.distinct(meter, false)
			}
			if !plan.isAgg {
				if len(plan.order) > 0 {
					return native.ordered(meter)
				}
				return native.project(), nil
			}
		}
	}
	memMask := plan.memoryMask(meter)
	materialized := make([][]storedRow, len(plan.rels))
	relWork := make([]int64, len(plan.rels))
	buffered := bufferedColumns(plan)
	for ri, rel := range plan.rels {
		if native != nil {
			relWork[ri] = nativeScanCost
			continue
		}
		if rel.lateral || plan.phys.relINLBounds[ri] != nil {
			continue
		}
		before := meter.Accrued
		rows, err := db.materializeRelBuffering(plan, ri, params, outer, nil, env.rng, env.ctes, meter, buffered[ri])
		if err != nil {
			return emitter{}, err
		}
		materialized[ri] = rows
		relWork[ri] = meter.Accrued - before
	}

	// Left-deep nested-loop join. `running` holds the combined rows over the relations joined
	// so far (starting with the first table's rows). For each join, concatenate every running
	// row with every right-table row; CROSS keeps all pairs, INNER keeps a pair iff its ON
	// predicate is TRUE (three-valued — a NULL join key never matches). LEFT/FULL additionally
	// emit each unmatched left row NULL-extended over the right side; RIGHT/FULL emit each
	// unmatched right row NULL-extended over the left side. The NULL-extension appends evaluate
	// no ON (no operator_eval — spec/design/cost.md §3). Output order is deterministic: running
	// order (outer) then right key order (inner), each unmatched left row after its (empty)
	// match run, all unmatched right rows last in right key order (CLAUDE.md §10).
	// A FROM-less SELECT has no relations: seed `running` with ONE virtual zero-column row
	// instead of a table's rows (grammar.md §34). No scan ran, so no scan cost accrued.
	var running []storedRow
	if len(plan.rels) >= 3 && len(plan.phys.relationOrder) == len(plan.rels) && len(plan.phys.joinSteps)+1 == len(plan.rels) {
		var err error
		running, err = db.execCostedNWayJoin(plan, env, meter, params, outer, materialized, relWork, len(plan.phys.joinSteps))
		if err != nil {
			return emitter{}, err
		}
	} else if len(plan.phys.relationOrder) == 2 {
		var err error
		running, err = db.execCostedTwoRelationJoin(plan, env, meter, params, outer, materialized, relWork)
		db.explainActual.join(plan.phys.hashJoin != nil, int64(len(running)))
		if err != nil {
			return emitter{}, err
		}
	} else {
		if len(plan.rels) > 0 {
			// The first relation's buffer moves into running (its charge transfers with it).
			running = materialized[0]
			materialized[0] = nil
		} else if fast {
			// (A FROM-less contradiction produces no virtual row either.)
			if err := meter.admitRow(nil); err != nil {
				return emitter{}, err
			}
			running = []storedRow{{}}
		}
		for k := range plan.joins {
			on := plan.joinOn(k)
			emitLeft := plan.joins[k].kind == joinLeft || plan.joins[k].kind == joinFull
			emitRight := plan.joins[k].kind == joinRight || plan.joins[k].kind == joinFull
			// NULL-pad widths come from the PLAN, never a sampled row, so they are correct even when
			// `running`/`rightRows` is empty: the right table begins at flat offset rels[k+1].offset
			// (= the width of every running row) and is that many columns wide.
			leftPad := plan.rels[k+1].offset
			rightPad := plan.rels[k+1].colCount
			var next []storedRow
			// A CORRELATED LATERAL relation (§44): re-materialize it ONCE PER combined left-hand row, with
			// that row pushed onto the outer-row stack as the body's immediate outer (the correlated-
			// subquery mechanism). The plan guarantees INNER/CROSS/LEFT here (RIGHT/FULL to a correlated
			// lateral is 42P10), so there is no unmatched-right emission.
			if plan.rels[k+1].lateral {
				for _, left := range running {
					latOuter := make([]storedRow, len(outer)+1)
					copy(latOuter, outer)
					latOuter[len(outer)] = left
					before := meter.Accrued
					rightRows, err := db.materializeRel(plan, k+1, params, latOuter, nil, env.rng, env.ctes, meter)
					if err != nil {
						return emitter{}, err
					}
					relWork[k+1] += meter.Accrued - before
					leftMatched := false
					for _, right := range rightRows {
						if err := meter.joinCandidate(true); err != nil {
							return emitter{}, err
						}
						combined := make(storedRow, 0, len(left)+len(right))
						combined = append(combined, left...)
						combined = append(combined, right...)
						keep := true
						if on != nil {
							v, err := on.evalFilter(combined, env, meter)
							if err != nil {
								return emitter{}, err
							}
							keep = v
						}
						if keep {
							if err := meter.admitRowMasked(combined, memMask); err != nil {
								return emitter{}, err
							}
							next = append(next, combined)
							leftMatched = true
						}
					}
					if emitLeft && !leftMatched {
						combined := make(storedRow, 0, len(left)+rightPad)
						combined = append(combined, left...)
						for i := 0; i < rightPad; i++ {
							combined = append(combined, NullValue())
						}
						if err := meter.admitRowMasked(combined, memMask); err != nil {
							return emitter{}, err
						}
						next = append(next, combined)
					}
					// The per-left-row re-materialization is consumed (memory.md §5.3).
					releaseRowsMasked(meter, rightRows, plan.relMasks[k+1])
				}
				releaseRowsMasked(meter, running, memMask)
				running = next
				db.explainActual.joinStep(plan, k, false, int64(len(next)), meter.Accrued, relWork)
				continue
			}
			// An INDEX-NESTED-LOOP inner relation (cost.md §3 "JOIN"): re-materialize it ONCE PER combined
			// left-hand row, its scan bounded per outer row by the SIBLING columns of that row (a
			// per-outer-row seek instead of a full scan). Detection restricts this to the RIGHT/nullable
			// side of an INNER/CROSS/LEFT join, so there is never an unmatched-RIGHT emission (RIGHT/FULL
			// are excluded — a preserved side cannot be bounded per outer row). The whole ON/WHERE stays
			// applied (the ON here, the WHERE below), so rows are unchanged.
			if plan.phys.relINLBounds[k+1] != nil {
				for _, left := range running {
					before := meter.Accrued
					rightRows, err := db.materializeRel(plan, k+1, params, outer, left, env.rng, env.ctes, meter)
					if err != nil {
						return emitter{}, err
					}
					relWork[k+1] += meter.Accrued - before
					leftMatched := false
					for _, right := range rightRows {
						if err := meter.PollStep(); err != nil {
							return emitter{}, err
						}
						combined := make(storedRow, 0, len(left)+len(right))
						combined = append(combined, left...)
						combined = append(combined, right...)
						keep := true
						if on != nil {
							v, err := on.evalFilter(combined, env, meter)
							if err != nil {
								return emitter{}, err
							}
							keep = v
						}
						if keep {
							if err := meter.admitRowMasked(combined, memMask); err != nil {
								return emitter{}, err
							}
							next = append(next, combined)
							leftMatched = true
						}
					}
					if emitLeft && !leftMatched {
						combined := make(storedRow, 0, len(left)+rightPad)
						combined = append(combined, left...)
						for i := 0; i < rightPad; i++ {
							combined = append(combined, NullValue())
						}
						if err := meter.admitRowMasked(combined, memMask); err != nil {
							return emitter{}, err
						}
						next = append(next, combined)
					}
					// The per-left-row re-materialization is consumed (memory.md §5.3).
					releaseRowsMasked(meter, rightRows, plan.relMasks[k+1])
				}
				releaseRowsMasked(meter, running, memMask)
				running = next
				db.explainActual.joinStep(plan, k, false, int64(len(next)), meter.Accrued, relWork)
				continue
			}
			rightRows := materialized[k+1]
			// The hash rule is currently exactly two inputs, so it can only own join 0. Build the right
			// input once, then probe left rows in running order. Candidate buckets retain right order and
			// the full ON is rechecked, reproducing nested-loop enumeration and LEFT null-extension.
			if k == 0 && plan.phys.hashJoin != nil {
				table, err := newHashJoinTable(plan.phys.hashJoin, plan.rels[1].offset, plan.rels[0].offset, rightRows, meter)
				if err != nil {
					return emitter{}, err
				}
				for _, left := range running {
					candidates, err := table.probe(plan.phys.hashJoin, left, meter)
					if err != nil {
						return emitter{}, err
					}
					leftMatched := false
					for _, right := range candidates {
						if err := meter.PollStep(); err != nil {
							return emitter{}, err
						}
						combined := make(storedRow, 0, len(left)+len(right))
						combined = append(combined, left...)
						combined = append(combined, right...)
						v, err := on.evalFilter(combined, env, meter)
						if err != nil {
							return emitter{}, err
						}
						if v {
							if err := meter.admitRowMasked(combined, memMask); err != nil {
								return emitter{}, err
							}
							next = append(next, combined)
							leftMatched = true
						}
					}
					if emitLeft && !leftMatched {
						combined := append(storedRow{}, left...)
						for i := 0; i < rightPad; i++ {
							combined = append(combined, NullValue())
						}
						if err := meter.admitRowMasked(combined, memMask); err != nil {
							return emitter{}, err
						}
						next = append(next, combined)
					}
				}
				releaseRowsMasked(meter, running, memMask)
				table.release() // the join step completed (memory.md §6.2)
				running = next
				db.explainActual.joinStep(plan, k, true, int64(len(next)), meter.Accrued, relWork)
				continue
			}
			rightMatched := make([]bool, len(rightRows))
			for _, left := range running {
				leftMatched := false
				for ri, right := range rightRows {
					if err := meter.joinCandidate(true); err != nil {
						return emitter{}, err
					}
					combined := make(storedRow, 0, len(left)+len(right))
					combined = append(combined, left...)
					combined = append(combined, right...)
					keep := true
					if on != nil {
						v, err := on.evalFilter(combined, env, meter)
						if err != nil {
							return emitter{}, err
						}
						keep = v
					}
					if keep {
						if err := meter.admitRowMasked(combined, memMask); err != nil {
							return emitter{}, err
						}
						next = append(next, combined)
						leftMatched = true
						rightMatched[ri] = true
					}
				}
				if emitLeft && !leftMatched {
					combined := make(storedRow, 0, len(left)+rightPad)
					combined = append(combined, left...)
					for i := 0; i < rightPad; i++ {
						combined = append(combined, NullValue())
					}
					if err := meter.admitRowMasked(combined, memMask); err != nil {
						return emitter{}, err
					}
					next = append(next, combined)
				}
			}
			if emitRight {
				for ri, right := range rightRows {
					if err := meter.PollStep(); err != nil {
						return emitter{}, err
					}
					if !rightMatched[ri] {
						combined := make(storedRow, 0, leftPad+len(right))
						for i := 0; i < leftPad; i++ {
							combined = append(combined, NullValue())
						}
						combined = append(combined, right...)
						if err := meter.admitRowMasked(combined, memMask); err != nil {
							return emitter{}, err
						}
						next = append(next, combined)
					}
				}
			}
			releaseRowsMasked(meter, running, memMask)
			running = next
			db.explainActual.joinStep(plan, k, false, int64(len(next)), meter.Accrued, relWork)
		}
	}
	// The join phase is complete: its relation buffers are consumed (memory.md §5.3). A relation
	// moved into running left an empty buffer here.
	for ri, rows := range materialized {
		releaseRowsMasked(meter, rows, plan.relMasks[ri])
	}

	// Scan labels can repeat (self joins), while the optimizer may render relations in physical
	// rather than authored order. Publish the accumulated leaf work in that same render order so
	// the label queues remain deterministic; dynamic INL/LATERAL probes contribute to one leaf.
	physicalTree := len(plan.rels) == 2 && len(plan.phys.relationOrder) == 2 ||
		len(plan.rels) >= 3 && len(plan.phys.relationOrder) == len(plan.rels) && len(plan.phys.joinSteps)+1 == len(plan.rels)
	relationOrder := make([]int, len(plan.rels))
	if physicalTree {
		copy(relationOrder, plan.phys.relationOrder)
	} else {
		for ordinal := range plan.rels {
			relationOrder[ordinal] = ordinal
		}
	}
	for _, ordinal := range relationOrder {
		node := selectActualRelNode(plan.rels[ordinal])
		if selectActualRootNode(plan) != node {
			db.explainActual.record(node, relWork[ordinal])
		}
	}

	if len(plan.rels) > 1 {
		node := "Nested Loop"
		if len(plan.rels) == 2 && plan.phys.hashJoin != nil || len(plan.phys.joinSteps) > 0 && plan.phys.joinSteps[len(plan.phys.joinSteps)-1].hashJoin != nil {
			node = "Hash Join"
		}
		if selectActualRootNode(plan) != node {
			db.explainActual.recordMeter(node, meter.Accrued)
		}
	}

	// WHERE over the combined rows. A WHERE arithmetic can trap (22003/22012); each surviving
	// combined row's filter accrues operator_eval. After a pushdown only the residual remains
	// (planner.md §3.2); the pushed conjuncts already ran as each relation was read.
	filter := plan.postJoinFilter()
	// The combined rows are in hand: the WHERE's host calls prefetch over them (extensibility.md
	// §4.2.1).
	var filterBatch *hostBatch
	if filter != nil {
		filterBatch = newHostBatch([]*rExpr{filter}, db.session.env.hosts)
	}
	if filter != nil {
		db.paths.add("filter/row", int64(len(running)), 0, 0)
	}
	var rows []storedRow
	for ri, row := range running {
		if err := meter.PollStep(); err != nil {
			return emitter{}, err
		}
		keep := true
		if filter != nil {
			if filterBatch != nil {
				filterBatch.setRow(ri, running, len(running), env, meter)
				env.hostBatch = filterBatch
			}
			v, err := filter.evalFilter(row, env, meter)
			env.hostBatch = nil
			if err != nil {
				return emitter{}, err
			}
			keep = v
		}
		if keep {
			rows = append(rows, row)
		} else {
			meter.releaseRowMasked(row, memMask)
		}
	}
	if filter != nil {
		if native == nil {
			db.explainActual.output("Filter", int64(len(rows)))
		}
		if selectActualRootNode(plan) != "Filter" {
			db.explainActual.recordMeter("Filter", meter.Accrued)
		}
	}

	if native != nil && len(plan.groupKeys) > 0 {
		result, ok, err := native.groupRows(meter, false)
		if err != nil {
			return emitter{}, err
		}
		if ok {
			if result.reader != nil {
				meter.releaseQuery(native.retained)
				return result.emit(plan, env, meter, nil, nil)
			}
			if err := admitAggRows(result.rows, meter); err != nil {
				return emitter{}, err
			}
			meter.releaseQuery(native.retained)
			return orderAggSyntheticRows(plan, result.rows, env, meter)
		}
		if err := native.each(func(row storedRow) error { rows = append(rows, row); return nil }); err != nil {
			return emitter{}, err
		}
		native = nil
	}

	// WINDOW stage (spec/design/window.md §5.2): a blocking operator over the post-WHERE rows,
	// running BEFORE the query ORDER BY / DISTINCT / LIMIT. Each window function's per-row result is
	// APPENDED to its row (so the projection reads result i at flat slot input_width+i); the rows
	// keep their scan order, and the query ORDER BY below re-sorts the extended rows. A window query
	// never enters the streaming fast-paths above. A GROUPED window query (§2) runs the window stage
	// over the GROUPED rows instead, inside the aggregate branch below — so it is gated to plain
	// (non-aggregate) windows here.
	if plan.hasWindow && !plan.isAgg {
		if err := applyWindowStage(rows, plan.windowSpecs, plan.windowKeys, env, meter); err != nil {
			return emitter{}, err
		}
		if selectActualRootNode(plan) != "Window" {
			db.explainActual.recordMeter("Window", meter.Accrued)
		}
	}

	// ORDER BY: stable sort applying each key left to right — the first non-equal key decides,
	// and a full tie keeps the scan order (SliceStable). Each key's NULL placement is decoupled
	// from its value-direction flip (spec/design/grammar.md §10). Aggregate queries sort their
	// GROUP rows in the aggregate branch below — not these pre-aggregation rows — so this is
	// gated to plain queries.
	distinctOrder := plan.projectedDistinctOrder()
	earlySort := int64(-1)
	if !plan.isAgg && len(plan.order) > 0 && distinctOrder == nil {
		before := meter.Accrued
		// Materialize each general-expression ORDER BY key (grammar.md §10): evaluate it against the
		// post-WHERE (post-window) row and append the value, so its sort slot final_width+k reads the
		// appended column and the slot-based sort below is unchanged — the window-key precedent. The
		// evaluation is metered per node (cost.md §3); a no-op for a column/ordinal-only ORDER BY.
		chargeOrderInput(meter, plan, int64(len(rows)))
		if err := materializeOrderExprs(rows, plan.orderExprs, env, meter); err != nil {
			return emitter{}, err
		}
		if plan.phys.topK != nil {
			// Rows the top-k selection drops are discarded (memory.md §5.3): release the input, then
			// re-reserve the kept rows (never more than was released).
			releaseRowsMasked(meter, rows, memMask)
			var err error
			rows, err = topKRows(rows, plan.order, *plan.phys.topK, meter.query, meter)
			if err = meter.costFirst(err); err != nil {
				return emitter{}, err
			}
			for _, row := range rows {
				if err := meter.admitRowMasked(row, memMask); err != nil {
					return emitter{}, err
				}
			}
		} else {
			if err := meter.costFirst(sortRows(rows, plan.order, meter.query, meter)); err != nil {
				return emitter{}, err
			}
		}
		earlySort = db.explainActual.sorted(plan, before, meter.Accrued)
		if plan.distinctOn > 0 {
			// DISTINCT ON (grammar.md §11.1): keep the first row of each key run; only the survivors
			// are windowed and projected below.
			rows = dedupSortedRuns(rows, plan.order[:plan.distinctOn], func(row storedRow) {
				meter.releaseRowMasked(row, memMask)
			})
			db.explainActual.output("Distinct", int64(len(rows)))
			if selectActualRootNode(plan) != "Distinct" {
				db.explainActual.recordMeter("Distinct", meter.Accrued)
			}
		}
	}

	// Build the emitter. The two paths differ in pipeline order (spec/design/grammar.md §11): without
	// DISTINCT the window slices the sorted source before projection. DISTINCT
	// checks every projected key, sorts survivors for direct column keys,
	// then applies the window.
	var em emitter
	if plan.isAgg {
		db.paths.rowAggregate(len(plan.groupKeys) != 0, int64(len(rows)))
		// Aggregate query — group + accumulate (aggregates.md §5). Bucket the post-WHERE rows by
		// their group-key values; the bucket key is the value-canonical distinctRowKey (it
		// collapses 1.5/1.50 and groups NULL with NULL), and the map is only an index — output
		// order comes from the insertion-ordered `groups`, never map iteration (no map-order leak
		// — CLAUDE.md §8/§10). Whole-table aggregation (no GROUP BY) is one pre-created empty-key
		// group, so it emits ONE row even over zero input; GROUP BY over an empty table creates no
		// groups -> zero rows. Each (row × aggregate) charges aggregate_accumulate; the operand's
		// own operator_evals accrue via eval; the bucketing/finalize is unmetered (cost.md §3).
		// Per group: its key values, one acc per aggregate, and one DISTINCT dedup set per
		// DISTINCT aggregate (nil for a plain aggregate — COUNT(DISTINCT x), aggregates.md §5).
		// The set keys on distinctRowKey, the same value-canonical form as the group-key
		// bucketing (so 1.5 == 1.50 and -0.0 == 0.0).
		type group struct {
			keys []Value
			accs []*acc
			seen []*keyMap[struct{}]
			// charge is the group's query-memory charge — its entry plus everything its accumulators
			// retain (memory.md §6.2/§6.3), released when the group is finalized.
			charge int64
		}
		newSeen := func() []*keyMap[struct{}] {
			s := make([]*keyMap[struct{}], len(plan.aggSpecs))
			for i, spec := range plan.aggSpecs {
				if spec.distinct {
					s[i] = newKeyMap[struct{}]()
				}
			}
			return s
		}
		newAccs := func() []*acc {
			a := make([]*acc, len(plan.aggSpecs))
			for i, spec := range plan.aggSpecs {
				a[i] = newAccFromSpec(spec, db.session.timeZone).bindHostSession(db, rng)
			}
			return a
		}
		// One grouping set per plan.groupSets (spec/design/aggregates.md §12): a plain GROUP BY /
		// whole-table aggregate has exactly one; ROLLUP / CUBE / GROUPING SETS have several. Each set is
		// bucketed independently over the SAME post-WHERE rows and its groups projected into the shared
		// synthetic row [master_columns…, aggregate_results…, GROUPING_results…]: a column not grouped
		// in this set is NULL, and each GROUPING() value comes from this set's mask. The scan
		// (storage_row_read) is upstream and counted once; aggregate_accumulate + operand evals accrue
		// per (set × row × passing aggregate). The per-set bucket index is never iterated — output order
		// comes from the insertion-ordered groups then the set order (no map-order leak — §8/§10).
		// Materialize the general-expression GROUP BY keys (aggregates.md §15): evaluate each per
		// post-WHERE row ONCE (charging its operator_evals, like an aggregate operand) and append the
		// value at flat slot inputWidth+k, so a master grouping-key index pointing there reads it. Done
		// before the (possibly multi-) grouping-set loop so each row is extended once and the values are
		// shared across sets. A plain column GROUP BY appends nothing.
		if len(plan.groupExprs) > 0 {
			for ri := range rows {
				if err := meter.Step(); err != nil {
					return emitter{}, err
				}
				for _, ge := range plan.groupExprs {
					v, gerr := ge.eval(rows[ri], env, meter)
					if gerr != nil {
						return emitter{}, gerr
					}
					if err := meter.admitValue(v); err != nil {
						return emitter{}, err
					}
					rows[ri] = append(rows[ri], v)
				}
			}
		}
		// The post-WHERE rows are in hand: the operands of the aggregates without a FILTER (each
		// evaluated once per row) prefetch their host calls over them, once per grouping set
		// (extensibility.md §4.2.1).
		var operandBatch *hostBatch
		{
			var operands []*rExpr
			for i := range plan.aggSpecs {
				spec := &plan.aggSpecs[i]
				if spec.filter == nil && spec.hypo == nil && spec.operand != nil {
					operands = append(operands, spec.operand)
				}
			}
			operandBatch = newHostBatch(operands, db.session.env.hosts)
		}
		var groupRows []storedRow
		for gsi := range plan.groupSets {
			gset := &plan.groupSets[gsi]
			index := newKeyMap[int]()
			operandBatch.reset()
			var groups []group
			// An empty grouping set (the () / whole-table grand total) is one pre-created group, so it
			// emits ONE row even over zero input; a non-empty set over empty input emits nothing.
			if len(gset.keyCols) == 0 {
				var entry int64
				if meter.queryMemoryActive() {
					entry = memEntryBytes(nil)
				}
				if err := meter.reserveQuery(entry); err != nil {
					return emitter{}, err
				}
				groups = append(groups, group{keys: nil, accs: newAccs(), seen: newSeen(), charge: entry})
				index.set(rowKey{}, 0)
				if native != nil {
					ok, err := native.tryFold(groups[0].accs, meter)
					if err != nil {
						return emitter{}, err
					}
					if !ok {
						groups[0].accs = newAccs()
						if err := native.each(func(row storedRow) error { rows = append(rows, row); return nil }); err != nil {
							return emitter{}, err
						}
						native = nil
					}
				}
			}
			for ri, row := range rows {
				if err := meter.Step(); err != nil { // enforce the cost ceiling per folded row (CLAUDE.md §13)
					return emitter{}, err
				}
				keys := make([]Value, len(gset.keyCols))
				for i, gk := range gset.keyCols {
					keys[i] = row[gk]
				}
				if err := chargeHashKeys(meter, keys); err != nil {
					return emitter{}, err
				}
				k := makeRowKey(keys)
				gi, ok := index.get(k)
				if !ok {
					var entry int64
					if meter.queryMemoryActive() {
						entry = memEntryBytes(keys)
					}
					if err := meter.reserveQuery(entry); err != nil {
						return emitter{}, err
					}
					gi = len(groups)
					index.set(k, gi)
					meter.Charge(costs.StateEntry)
					groups = append(groups, group{keys: keys, accs: newAccs(), seen: newSeen(), charge: entry})
				}
				for i, spec := range plan.aggSpecs {
					// FILTER (WHERE cond): a row for which the filter is not TRUE (FALSE or NULL)
					// contributes nothing to THIS aggregate — its operand is not evaluated and it is not
					// accumulated (aggregates.md §11). The filter's own operator_evals are charged (it is
					// evaluated per row, like the operand); aggregate_accumulate is charged only for a row
					// that passes. The pass/fold decision is deterministic (scan order is cross-core
					// identical), so the metered cost is identical across cores.
					if spec.filter != nil {
						fv, ferr := spec.filter.eval(row, env, meter)
						if ferr != nil {
							return emitter{}, ferr
						}
						if !fv.isTrue() {
							continue
						}
					}
					meter.Charge(costs.AggregateAccumulate)
					// A hypothetical-set aggregate (rank/dense_rank/… — aggregates.md §19) buffers the
					// row's WITHIN GROUP key TUPLE (no NULL-skip — every row counts, sorted by NULLS
					// FIRST/LAST). The hypothetical row itself is evaluated per group at finalize. No
					// DISTINCT (rejected at resolve).
					if spec.hypo != nil {
						tuple := make([]Value, len(spec.hypo.keys))
						for ki, k := range spec.hypo.keys {
							kv, kerr := k.eval(row, env, meter)
							if kerr != nil {
								return emitter{}, kerr
							}
							if err := chargeSortKey(meter, kv, spec.hypo.sorts[ki].collation); err != nil {
								return emitter{}, err
							}
							tuple[ki] = kv
						}
						if meter.queryMemoryActive() {
							bytes := memRowBytes(tuple)
							if err := meter.reserveQuery(bytes); err != nil {
								return emitter{}, err
							}
							groups[gi].charge += bytes
						}
						a := groups[gi].accs[i]
						a.hypoRows = append(a.hypoRows, tuple)
						continue
					}
					v := NullValue() // COUNT(*) ignores the value
					if spec.operand != nil {
						if operandBatch != nil {
							operandBatch.setRow(ri, rows, len(rows), env, meter)
							env.hostBatch = operandBatch
						}
						var verr error
						v, verr = spec.operand.eval(row, env, meter)
						env.hostBatch = nil
						if verr != nil {
							return emitter{}, verr
						}
					}
					// An in-aggregate ORDER BY's keys are evaluated per passing row, after the argument
					// and before the DISTINCT check (aggregates.md §22).
					var tuple []Value
					if spec.order != nil {
						var terr error
						if tuple, terr = aggOrderTuple(spec.order, v, row, env, meter); terr != nil {
							return emitter{}, terr
						}
					}
					// DISTINCT: skip any value already folded into this group — the FIRST occurrence in
					// scan order wins, so the set of folded values (and the decimal_work fold charges) is
					// order-deterministic and cross-core identical. A NULL is skipped too, except by the
					// JSON array aggregates, which fold it (aggregates.md §5).
					if seen := groups[gi].seen[i]; seen != nil {
						if v.IsNull() && !spec.distinctKeepsNull() {
							continue
						}
						if err := chargeHashKey(meter, v); err != nil {
							return emitter{}, err
						}
						if !seen.add(makeRowKey([]Value{v}), struct{}{}) {
							continue
						}
						if meter.queryMemoryActive() {
							bytes := memEntryBytes([]Value{v})
							if err := meter.reserveQuery(bytes); err != nil {
								return emitter{}, err
							}
							groups[gi].charge += bytes
						}
						meter.Charge(costs.StateEntry)
					}
					// An ordered aggregate buffers the tuple (its retention charged like the
					// hypothetical-set tuples); the fold runs in key order at finalize.
					if tuple != nil {
						if meter.queryMemoryActive() {
							bytes := memRowBytes(tuple)
							if err := meter.reserveQuery(bytes); err != nil {
								return emitter{}, err
							}
							groups[gi].charge += bytes
						}
						a := groups[gi].accs[i]
						a.ordRows = append(a.ordRows, tuple)
						continue
					}
					if ferr := groups[gi].accs[i].foldCharged(v, meter, &groups[gi].charge); ferr != nil {
						return emitter{}, ferr
					}
				}
			}
			// Build one synthetic row per group of this set: each master grouping column's value (NULL
			// where this set doesn't group it), then the aggregate results, then each GROUPING() value
			// (computed from this set's mask — spec/design/aggregates.md §12).
			for gi := range groups {
				g := &groups[gi]
				srow := make([]Value, 0, len(plan.groupKeys)+len(plan.aggSpecs)+len(plan.groupingSpecs))
				for _, src := range gset.slotSrc {
					if src < 0 {
						srow = append(srow, NullValue())
					} else {
						srow = append(srow, g.keys[src])
					}
				}
				for si, a := range g.accs {
					// An ordered-set aggregate's percentile fraction (the direct argument) is
					// evaluated PER GROUP here, against the synthetic row's grouping-key values
					// (aggregates.md §13/§17) — so it may reference grouping columns. Unmetered
					// (the finalize step, like the sort), via a scratch meter. mode has none.
					if fe := plan.aggSpecs[si].osaFrac; fe != nil {
						fv, ferr := fe.evalUnmetered(srow, env, meter)
						if ferr != nil {
							return emitter{}, ferr
						}
						a.osaFrac = &fv
					}
					// A hypothetical-set aggregate is finalized INLINE here (not via acc.finalize)
					// because it needs the spec's per-key sort specs: evaluate the hypothetical row's
					// direct args per group (against the synthetic row, like a fraction — unmetered
					// scratch meter), then count its rank among the buffered key tuples (aggregates.md §19).
					if hp := plan.aggSpecs[si].hypo; hp != nil {
						hyp := make([]Value, len(hp.args))
						for ai, arg := range hp.args {
							av, aerr := arg.evalUnmetered(srow, env, meter)
							if aerr != nil {
								return emitter{}, aerr
							}
							hyp[ai] = av
						}
						v, ferr := finalizeHypothetical(a.plan, a.hypoRows, hyp, hp.sorts)
						if ferr != nil {
							return emitter{}, ferr
						}
						srow = append(srow, v)
						continue
					}
					// An in-aggregate ORDER BY (aggregates.md §22): fold the buffered arguments in key
					// order into the plan's own accumulator, charging the fold (its decimal_work /
					// generated_row and its retention) as usual.
					var v Value
					var ferr error
					if a.ordered {
						spec := plan.aggSpecs[si]
						inner := newAccFromSpecUnordered(spec, db.session.timeZone).bindHostSession(db, rng)
						for _, v := range sortAggOrderRows(a.ordRows, spec.order) {
							if err := meter.Step(); err != nil {
								return emitter{}, err
							}
							if ferr := inner.foldCharged(v, meter, &g.charge); ferr != nil {
								return emitter{}, ferr
							}
						}
						// A host ordered-set aggregate's direct arguments, evaluated per group
						// against the synthetic row like a percentile fraction (unmetered).
						if inner.direct, ferr = evalDirectArgs(spec.direct, srow, env, meter); ferr != nil {
							return emitter{}, ferr
						}
						v, ferr = inner.finalize(meter)
					} else {
						v, ferr = a.finalizeMetered(meter)
					}
					if ferr != nil {
						return emitter{}, ferr
					}
					srow = append(srow, v)
				}
				for _, positions := range plan.groupingSpecs {
					srow = append(srow, IntValue(groupingValue(positions, gset.mask)))
				}
				// The finalized group's operator state gives way to its row (memory.md §6.2).
				meter.releaseQuery(g.charge)
				if err := meter.admitRow(srow); err != nil {
					return emitter{}, err
				}
				groupRows = append(groupRows, srow)
			}
		}
		// Aggregation consumed the post-WHERE rows (memory.md §5.3).
		if native != nil {
			meter.releaseQuery(native.retained)
		}
		releaseRowsMasked(meter, rows, memMask)
		// HAVING: filter the grouped rows (after aggregation, before ORDER BY). The predicate is
		// evaluated against each group's synthetic row (charging its operator_evals per group);
		// only a TRUE result keeps the group. A dropped group charges no row_produced (§8).
		if plan.having != nil {
			kept := groupRows[:0:0]
			for _, srow := range groupRows {
				if err := meter.PollStep(); err != nil {
					return emitter{}, err
				}
				v, herr := plan.having.evalFilter(srow, env, meter)
				if herr != nil {
					return emitter{}, herr
				}
				if v {
					kept = append(kept, srow)
				} else {
					meter.releaseRow(srow)
				}
			}
			groupRows = kept
		}
		db.explainActual.output("Aggregate", int64(len(groupRows)))
		if selectActualRootNode(plan) != "Aggregate" {
			db.explainActual.recordMeter("Aggregate", meter.Accrued)
		}
		// WINDOW stage over the grouped rows (spec/design/window.md §2): runs AFTER GROUP BY/HAVING
		// and BEFORE the query ORDER BY. It appends each window result to the grouped row
		// [group_keys…, agg_results…], so the projection reads window result w at slot
		// len(groupKeys)+len(aggSpecs)+w (the rebased slot — §5.1). The group-key slots the ORDER BY
		// below sorts on are unchanged (they precede the appended results).
		if plan.hasWindow {
			if err := applyWindowStage(groupRows, plan.windowSpecs, plan.windowKeys, env, meter); err != nil {
				return emitter{}, err
			}
			if selectActualRootNode(plan) != "Window" {
				db.explainActual.recordMeter("Window", meter.Accrued)
			}
		}
		// ORDER BY over the grouped output (a column/ordinal key is a synthetic group-key slot; an
		// expression key is materialized against the grouped row and appended — grammar.md §10).
		if len(plan.order) > 0 {
			before := meter.Accrued
			chargeOrderInput(meter, plan, int64(len(groupRows)))
			if err := materializeOrderExprs(groupRows, plan.orderExprs, env, meter); err != nil {
				return emitter{}, err
			}
			if err := meter.costFirst(sortRows(groupRows, plan.order, meter.query, meter)); err != nil {
				return emitter{}, err
			}
			earlySort = db.explainActual.sorted(plan, before, meter.Accrued)
			if plan.distinctOn > 0 {
				// DISTINCT ON over the sorted group rows (grammar.md §11.1).
				groupRows = dedupSortedRuns(groupRows, plan.order[:plan.distinctOn], func(row storedRow) {
					meter.releaseRow(row)
				})
				db.explainActual.output("Distinct", int64(len(groupRows)))
				if selectActualRootNode(plan) != "Distinct" {
					db.explainActual.recordMeter("Distinct", meter.Accrued)
				}
			}
		}
		if plan.distinct {
			// SELECT DISTINCT: project EVERY grouped row (charging its projection operator_evals,
			// the §3 asymmetry — like the non-aggregate DISTINCT path below), dedup by equality
			// keeping the first occurrence in the (already ORDER-BY-sorted) order, then LIMIT/OFFSET.
			// `seen` is membership-only; output order comes from the deterministic group iteration /
			// sort, never map iteration (no map-order leak — CLAUDE.md §8/§10).
			seen := newKeyMap[struct{}]()
			var distinctRows [][]Value
			var seenCharge int64 // the dedup set's entries (memory.md §6.2)
			for _, srow := range groupRows {
				projected := make([]Value, len(plan.projections))
				for i, p := range plan.projections {
					v, perr := p.eval(srow, env, meter)
					if perr != nil {
						return emitter{}, perr
					}
					projected[i] = v
				}
				if err := chargeHashKeys(meter, projected); err != nil {
					return emitter{}, err
				}
				if seen.add(makeRowKey(projected), struct{}{}) {
					if meter.queryMemoryActive() {
						bytes := memEntryBytes(projected)
						if err := meter.reserveQuery(bytes); err != nil {
							return emitter{}, err
						}
						seenCharge += bytes
					}
					if err := meter.admitRow(projected); err != nil {
						return emitter{}, err
					}
					meter.Charge(costs.StateEntry)
					distinctRows = append(distinctRows, projected)
				}
			}
			meter.releaseQuery(seenCharge)
			releaseRows(meter, groupRows)
			db.explainActual.plainDistinct(plan, int64(len(distinctRows)), meter.Accrued, earlySort)
			// The dedup already projected every grouped row (the §3 asymmetry, charged above), so
			// emission is Identity — window + charge row_produced, deferred to the drive (streaming.md §4).
			start, end := plan.windowBounds(int64(len(distinctRows)))
			em = emitter{final: distinctRows, start: start, end: end, mode: emitIdentity}
		} else {
			// Window then project on emission; only an emitted row charges row_produced + projection
			// cost. Deferred to the drive (streaming.md §4).
			start, end := plan.windowBounds(int64(len(groupRows)))
			em = emitter{src: groupRows, start: start, end: end, mode: emitProject}
		}
	} else if plan.distinct {
		// Project every filtered row (charging projection cost per row, the §3 asymmetry),
		// keeping first occurrences. `seen` is membership-only: output order comes from the
		// deterministic source iteration, never from map iteration (no map-order leak —
		// CLAUDE.md §8/§10).
		seen := newKeyMap[struct{}]()
		var distinctRows [][]Value
		var seenCharge int64 // the dedup set's entries (memory.md §6.2)
		for _, row := range rows {
			projected := make([]Value, len(plan.projections))
			for i, p := range plan.projections {
				v, err := p.eval(row, env, meter)
				if err != nil {
					return emitter{}, err
				}
				projected[i] = v
			}
			if err := chargeHashKeys(meter, projected); err != nil {
				return emitter{}, err
			}
			if seen.add(makeRowKey(projected), struct{}{}) {
				if meter.queryMemoryActive() {
					bytes := memEntryBytes(projected)
					if err := meter.reserveQuery(bytes); err != nil {
						return emitter{}, err
					}
					seenCharge += bytes
				}
				if err := meter.admitRow(projected); err != nil {
					return emitter{}, err
				}
				meter.Charge(costs.StateEntry)
				distinctRows = append(distinctRows, projected)
			}
		}
		meter.releaseQuery(seenCharge)
		releaseRowsMasked(meter, rows, memMask)
		db.explainActual.plainDistinct(plan, int64(len(distinctRows)), meter.Accrued, earlySort)
		if distinctOrder != nil {
			chargeOrderInput(meter, plan, int64(len(distinctRows)))
			if err := meter.costFirst(sortRows(distinctRows, distinctOrder, meter.query, meter)); err != nil {
				return emitter{}, err
			}
			if selectActualRootNode(plan) != "Sort" {
				db.explainActual.recordMeter("Sort", meter.Accrued)
			}
		}
		// LIMIT / OFFSET applies to the DISTINCT rows; only the emitted rows charge RowProduced
		// (spec/design/cost.md §3). The rows were already projected for their dedup key (the §3
		// asymmetry, charged above), so emission is Identity — deferred to the drive (streaming.md §4).
		start, end := plan.windowBounds(int64(len(distinctRows)))
		em = emitter{final: distinctRows, start: start, end: end, mode: emitIdentity}
	} else {
		// Window the sorted rows BEFORE projection, so rows skipped by OFFSET or excluded by LIMIT
		// accrue no row_produced/projection cost (they were still scanned + filtered above). Producing
		// a row, and each projection-list evaluation, accrue cost on emission — deferred to the drive
		// (streaming.md §4). (ORDER BY's sort comparisons are not metered — spec/design/cost.md §3.)
		start, end := plan.windowBounds(int64(len(rows)))
		em = emitter{src: rows, start: start, end: end, mode: emitProject}
	}
	return em, nil
}

func (plan *selectPlan) windowBounds(n int64) (int64, int64) {
	return windowBounds(n, plan.limit, plan.offset)
}

// Clamp in the i64 domain before indexing. LIMIT and OFFSET are
// nonnegative, but either may exceed the machine's index range.
func windowBounds(n int64, limit, offset *int64) (int64, int64) {
	var start int64
	if offset != nil {
		start = min(n, *offset)
	}
	end := n
	if limit != nil {
		end = start + min(n-start, *limit)
	}
	return start, end
}

// ---- Uncorrelated subquery folding (spec/design/grammar.md §26) ----------------------
//
// After the whole statement tree is planned + the parameters bound, this bottom-up pass walks
// every reSubquery node in the plan tree: it first folds within the node's own sub-plan, then —
// if the subquery references NO enclosing scope (a global constant, PG's "initplan") — turns it
// into an reInitPlan whose shared slot runs it at most once, on its first use (forceInitPlan),
// charging its cost once to the meter that reaches it (cost.md §3). A WHERE / join ON filter's
// key-bound sources run now instead (foldUncorrelatedInFilter). A CORRELATED subquery is left in
// place; the evaluator re-executes it per outer row.

// forceInitPlan runs an uncorrelated subquery on its first use and keeps its result (grammar.md §26,
// cost.md §3 "Subqueries"): its cost is charged to m here, once; every later use reads the result.
func (db *engine) forceInitPlan(e *rExpr, params []Value, ctes cteCtx, m *costMeter) error {
	cost, err := db.runInitPlan(e, params, ctes)
	if err != nil {
		return err
	}
	m.chargeNested(cost)
	return nil
}

// runInitPlan runs e's subquery unless it already ran, returning the cost this call incurred (0 when
// it had already run).
func (db *engine) runInitPlan(e *rExpr, params []Value, ctes cteCtx) (int64, error) {
	slot := e.init
	if slot.ran {
		return 0, nil
	}
	r, cost, err := db.execHiddenQueryPlan(e.subPlan, nil, params, ctes)
	if err != nil {
		return 0, err
	}

	switch e.subKind {
	case sqScalar:
		if r.count() > 1 {
			return 0, newError(CardinalityViolation, "more than one row returned by a subquery used as an expression")
		}
		val := NullValue()
		if r.count() == 1 {
			val = subqueryRowValue(r.row(0), e.rowValued)
		}
		slot.scalar = valueToRExpr(val)
	case sqArray:
		val, err := arraySubquery(e.subPlan, r)
		if err != nil {
			return 0, err
		}
		slot.scalar = valueToRExpr(val)
	case sqExists:
		slot.exists = (r.count() > 0) != e.negated
	case sqIn, sqQuantified:
		members, c, err := r.membership(db, e)
		if err != nil {
			return 0, err
		}
		// Conversions use a scratch meter. The caller imports the whole
		// initplan cost as already charged to this session.
		if c > 0 {
			db.session.newMeter().Charge(c)
			cost += c
		}
		slot.members = members
	}
	slot.ran = true
	// An open lane attempt forgets this run if it is discarded (cost.md §6.1).
	if n := len(db.attemptInits); n > 0 {
		db.attemptInits[n-1] = append(db.attemptInits[n-1], slot)
	}
	return cost, nil
}

// beginAttemptInits opens a lane attempt's record of the uncorrelated subqueries it runs.
func (db *engine) beginAttemptInits() {
	db.attemptInits = append(db.attemptInits, nil)
}

// endAttemptInits closes the innermost attempt's record: a discarded attempt clears every result it
// produced, an accepted one passes them to the enclosing attempt (whose own discard must clear them
// too).
func (db *engine) endAttemptInits(accepted bool) {
	n := len(db.attemptInits)
	if n == 0 {
		return
	}
	ran := db.attemptInits[n-1]
	db.attemptInits = db.attemptInits[:n-1]
	if !accepted {
		for _, slot := range ran {
			slot.reset()
		}
	} else if n > 1 {
		db.attemptInits[n-2] = append(db.attemptInits[n-2], ran...)
	}
}

// boundCapableInit reports whether an uncorrelated membership subquery's values can be a key's points
// (cost.md §3 "OR / IN-list"): a non-negated, non-row-valued IN or `= ANY` with point-capable values
// over a bare column.
func boundCapableInit(e *rExpr) bool {
	if e.kind != reInitPlan || !(e.elemExact || e.elemPromoted) || e.negated || e.rowValued {
		return false
	}
	if e.lhs == nil || e.lhs.kind != reColumn {
		return false
	}
	return e.subKind == sqIn || (e.subKind == sqQuantified && e.op == opEq && !e.quantAll)
}

// runBoundCapableInits runs, now, the uncorrelated subqueries a filter could take a key bound from
// (grammar.md §26): `col IN (SELECT …)` and `col = ANY (SELECT …)` over a bare column with
// point-capable values, reached from the filter root through AND / OR alone. A bound reads their
// values when its scan starts, and a mutation chooses its access path from them, so they run when the
// block is set up, in filter order; every other uncorrelated subquery waits for its first use.
func (db *engine) runBoundCapableInits(filter *rExpr, bound []Value, ctes cteCtx, cost *int64) error {
	if db.explainMarkOnly {
		return nil
	}
	for _, e := range boundCapableInits(filter) {
		c, err := db.runInitPlan(e, bound, ctes)
		if err != nil {
			return err
		}
		*cost += c
	}
	return nil
}

// boundCapableInits is a filter's key-bound uncorrelated subqueries, in filter order: `col IN
// (SELECT …)` and `col = ANY (SELECT …)` over a bare column with point-capable values, reached from
// the filter root through AND / OR alone. An explicit stack, so a long AND / OR chain (an IN list's
// desugar) does not grow the native stack (cost.md §7f); pushing the right side first keeps
// left-to-right order.
func boundCapableInits(filter *rExpr) []*rExpr {
	var out []*rExpr
	stack := []*rExpr{filter}
	for len(stack) > 0 {
		e := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		switch {
		case e.kind == reAnd || e.kind == reOr:
			stack = append(stack, e.rhs, e.lhs)
		case e.kind == reInList:
			for i := len(e.sargs) - 1; i >= 0; i-- {
				stack = append(stack, e.sargs[i])
			}
		case boundCapableInit(e):
			out = append(out, e)
		}
	}
	return out
}

// foldUncorrelatedDeferred folds a derived-table, view, or CTE body (cost.md §3 "Subqueries"): its
// uncorrelated subqueries become shared slots exactly as anywhere else, but nothing runs now — the
// body's key-bound ones run when its block is set up (runBlockBoundInits), every other one on first
// use. Marking runs nothing (the explainMarkOnly rule), so the pass needs no CTE context for the
// body.
func (db *engine) foldUncorrelatedDeferred(plan *queryPlan, bound []Value, ctes cteCtx, cost *int64) error {
	was := db.explainMarkOnly
	db.explainMarkOnly = true
	err := db.foldUncorrelatedInPlan(plan, bound, ctes, cost)
	db.explainMarkOnly = was
	return err
}

// foldUncorrelatedInBindings folds every query CTE body of a WITH (and each
// recursive term) as a deferred body (foldUncorrelatedDeferred).
func (db *engine) foldUncorrelatedInBindings(bindings []*cteBinding, bound []Value) error {
	var ignored int64
	for _, b := range bindings {
		if b.dm == nil {
			if err := db.foldUncorrelatedDeferred(&b.plan, bound, cteCtx{}, &ignored); err != nil {
				return err
			}
		}
		if b.recursive != nil {
			if err := db.foldUncorrelatedDeferred(&b.recursive.plan, bound, cteCtx{}, &ignored); err != nil {
				return err
			}
		}
	}
	return nil
}

// runBlockBoundInits runs a deferred body's key-bound uncorrelated subqueries as its block is set
// up — before its scans open, in ON-then-WHERE order (cost.md §3 "Subqueries"). Each runs once per
// statement; a later run of the body finds it done.
func (db *engine) runBlockBoundInits(plan *selectPlan, params []Value, ctes cteCtx, meter *costMeter) error {
	if !plan.deferredBoundInits {
		return nil
	}
	run := func(f *rExpr) error {
		var cost int64
		err := db.runBoundCapableInits(f, params, ctes, &cost)
		meter.chargeNested(cost)
		return err
	}
	for k := range plan.joins {
		if plan.joins[k].on != nil {
			if err := run(plan.joins[k].on); err != nil {
				return err
			}
		}
	}
	if plan.filter != nil {
		return run(plan.filter)
	}
	return nil
}

// foldUncorrelatedInFilter marks a WHERE / ON filter's uncorrelated subqueries and runs the
// bound-capable ones now.
func (db *engine) foldUncorrelatedInFilter(filter *rExpr, bound []Value, ctes cteCtx, cost *int64) error {
	if err := db.foldUncorrelatedInRExpr(filter, bound, ctes, cost); err != nil {
		return err
	}
	return db.runBoundCapableInits(filter, bound, ctes, cost)
}

func (db *engine) foldUncorrelatedInPlan(plan *queryPlan, bound []Value, ctes cteCtx, cost *int64) error {
	frame := 1
	if db.explainActual != nil {
		frame += len(db.explainActual.frames)
	}
	return db.foldUncorrelatedInPlanAt(plan, bound, ctes, cost, frame)
}

func (db *engine) foldUncorrelatedInPlanAt(plan *queryPlan, bound []Value, ctes cteCtx, cost *int64, frame int) error {
	if plan.sel != nil {
		return db.foldUncorrelatedInSelectAt(plan.sel, bound, ctes, cost, frame)
	}
	if plan.values != nil {
		// A VALUES-body value may itself hold an (uncorrelated) scalar subquery to fold once before
		// the rows are produced (grammar.md §42; the §26 fold).
		for r := range plan.values.rows {
			for c := range plan.values.rows[r] {
				if err := db.foldUncorrelatedInRExpr(plan.values.rows[r][c], bound, ctes, cost); err != nil {
					return err
				}
			}
		}
		return nil
	}
	if plan.with != nil {
		// Defer key sources until the node's block opens in its own CTE context (cte.md §7).
		if err := db.foldUncorrelatedInBindings(plan.with.bindings, bound); err != nil {
			return err
		}
		return db.foldUncorrelatedDeferred(&plan.with.body, bound, ctes, cost)
	}
	if err := db.foldUncorrelatedInPlanAt(&plan.setop.lhs, bound, ctes, cost, frame+1); err != nil {
		return err
	}
	return db.foldUncorrelatedInPlanAt(&plan.setop.rhs, bound, ctes, cost, frame+1)
}

func (db *engine) foldUncorrelatedInSelect(sp *selectPlan, bound []Value, ctes cteCtx, cost *int64) error {
	frame := 1
	if db.explainActual != nil {
		frame += len(db.explainActual.frames)
	}
	return db.foldUncorrelatedInSelectAt(sp, bound, ctes, cost, frame)
}

func (db *engine) foldUncorrelatedInSelectAt(sp *selectPlan, bound []Value, ctes cteCtx, cost *int64, frame int) error {
	for k := range sp.joins {
		if sp.joins[k].on != nil {
			if err := db.foldUncorrelatedInFilter(sp.joins[k].on, bound, ctes, cost); err != nil {
				return err
			}
		}
	}
	if sp.filter != nil {
		before := *cost
		if err := db.foldUncorrelatedInFilter(sp.filter, bound, ctes, cost); err != nil {
			return err
		}
		db.explainActual.recordFolded(frame, "Filter", *cost-before)
	}
	if sp.having != nil {
		if err := db.foldUncorrelatedInRExpr(sp.having, bound, ctes, cost); err != nil {
			return err
		}
	}
	// Every expression the query evaluates is visited, so an uncorrelated subquery anywhere in it
	// becomes a shared slot that runs at most once, on first use (cost.md "Subqueries"): a
	// GROUP BY / ORDER BY / window key, an aggregate's FILTER or direct argument, and a window
	// function's arguments included.
	for _, ge := range sp.groupExprs {
		if err := db.foldUncorrelatedInRExpr(ge, bound, ctes, cost); err != nil {
			return err
		}
	}
	for i := range sp.aggSpecs {
		s := &sp.aggSpecs[i]
		if s.operand != nil {
			if err := db.foldUncorrelatedInRExpr(s.operand, bound, ctes, cost); err != nil {
				return err
			}
		}
		if s.filter != nil {
			if err := db.foldUncorrelatedInRExpr(s.filter, bound, ctes, cost); err != nil {
				return err
			}
		}
		if o := s.order; o != nil {
			for _, k := range o.keys {
				if err := db.foldUncorrelatedInRExpr(k, bound, ctes, cost); err != nil {
					return err
				}
			}
		}
		if s.osaFrac != nil {
			if err := db.foldUncorrelatedInRExpr(s.osaFrac, bound, ctes, cost); err != nil {
				return err
			}
		}
		for _, e := range s.direct {
			if err := db.foldUncorrelatedInRExpr(e, bound, ctes, cost); err != nil {
				return err
			}
		}
		if h := s.hypo; h != nil {
			for _, e := range h.args {
				if err := db.foldUncorrelatedInRExpr(e, bound, ctes, cost); err != nil {
					return err
				}
			}
			for _, e := range h.keys {
				if err := db.foldUncorrelatedInRExpr(e, bound, ctes, cost); err != nil {
					return err
				}
			}
		}
	}
	for _, wk := range sp.windowKeys {
		if err := db.foldUncorrelatedInRExpr(wk, bound, ctes, cost); err != nil {
			return err
		}
	}
	for i := range sp.windowSpecs {
		w := &sp.windowSpecs[i]
		for _, a := range w.args {
			if err := db.foldUncorrelatedInRExpr(a, bound, ctes, cost); err != nil {
				return err
			}
		}
		if w.filter != nil {
			if err := db.foldUncorrelatedInRExpr(w.filter, bound, ctes, cost); err != nil {
				return err
			}
		}
	}
	for _, p := range sp.projections {
		if err := db.foldUncorrelatedInRExpr(p, bound, ctes, cost); err != nil {
			return err
		}
	}
	for _, oe := range sp.orderExprs {
		if err := db.foldUncorrelatedInRExpr(oe, bound, ctes, cost); err != nil {
			return err
		}
	}
	// A set-returning relation's arguments may themselves contain an (uncorrelated) subquery to
	// fold once before the generator runs (functions.md §10).
	for i := range sp.rels {
		if sp.rels[i].srf != nil {
			for _, a := range sp.rels[i].srf.args {
				if err := db.foldUncorrelatedInRExpr(a, bound, ctes, cost); err != nil {
					return err
				}
			}
		}
	}
	// A derived-table, view, LATERAL, or planned CTE-reference body folds too, as a deferred body:
	// its globally-uncorrelated subqueries run once per statement, not with each body row (cost.md
	// §3 "Subqueries").
	for i := range sp.rels {
		if sp.rels[i].derived != nil {
			if err := db.foldUncorrelatedDeferred(sp.rels[i].derived, bound, ctes, cost); err != nil {
				return err
			}
		}
	}
	// In a deferred body nothing ran above; its key-bound subqueries run when the block is set up.
	if db.explainMarkOnly {
		has := sp.filter != nil && len(boundCapableInits(sp.filter)) > 0
		for k := range sp.joins {
			has = has || (sp.joins[k].on != nil && len(boundCapableInits(sp.joins[k].on)) > 0)
		}
		sp.deferredBoundInits = has
	}
	return nil
}

// foldUncorrelatedInRExpr marks this node if it is an uncorrelated reSubquery, else recurses into
// its children. A reSubquery is mutated IN PLACE so every pointer to it sees the mark.
func (db *engine) foldUncorrelatedInRExpr(e *rExpr, bound []Value, ctes cteCtx, cost *int64) error {
	if e.kind == reSubquery {
		// Bottom-up: fold within this subquery's own sub-plan (and its IN lhs) first, so a
		// globally-uncorrelated subquery nested inside it is already a constant before we run it.
		if e.lhs != nil {
			if err := db.foldUncorrelatedInRExpr(e.lhs, bound, ctes, cost); err != nil {
				return err
			}
		}
		if db.explainActual != nil {
			db.explainActual.foldSuppress++
		}
		err := db.foldUncorrelatedInPlan(e.subPlan, bound, ctes, cost)
		if db.explainActual != nil {
			db.explainActual.foldSuppress--
		}
		if err != nil {
			return err
		}
		if e.subPlan.readsNestedCTE || queryPlanReferencesOuter(e.subPlan, 0) {
			return nil // the enclosing row or a nested CTE may change on each run
		}
		// Uncorrelated: it becomes an reInitPlan whose shared slot runs it on first use (grammar.md
		// §26). Mutated in place, so a bound planned over this node reads the slot when its scan starts.
		e.kind = reInitPlan
		e.init = &initPlan{}
		return nil
	}
	if e.kind == reInitPlan {
		// Marked by an earlier pass over the same plan; it keeps its slot.
		return nil
	}
	// Recurse into the children of every other node (a subquery may nest anywhere). The fields
	// are only set for the relevant node kinds, so this is exhaustive without a per-kind switch.
	if (e.kind == reAnd || e.kind == reOr) && e.lhs.kind == e.kind {
		// A left-deep AND / OR chain (an IN list's desugar, grammar.md §20) is folded along its
		// left spine iteratively, not by recursing into each lhs, so the stack does not grow with
		// the chain (cost.md §7f). The order is the recursive one's — the deepest lhs, then each
		// rhs from the deepest node up — so subqueries run, and errors surface, in list order.
		var spine []*rExpr
		node := e
		for node.kind == e.kind {
			spine = append(spine, node)
			node = node.lhs
		}
		if err := db.foldUncorrelatedInRExpr(node, bound, ctes, cost); err != nil {
			return err
		}
		for i := len(spine) - 1; i >= 0; i-- {
			if err := db.foldUncorrelatedInRExpr(spine[i].rhs, bound, ctes, cost); err != nil {
				return err
			}
		}
		return nil
	}
	if e.operand != nil {
		if err := db.foldUncorrelatedInRExpr(e.operand, bound, ctes, cost); err != nil {
			return err
		}
	}
	if e.lhs != nil {
		if err := db.foldUncorrelatedInRExpr(e.lhs, bound, ctes, cost); err != nil {
			return err
		}
	}
	if e.rhs != nil {
		if err := db.foldUncorrelatedInRExpr(e.rhs, bound, ctes, cost); err != nil {
			return err
		}
	}
	for _, arm := range e.caseArms {
		if err := db.foldUncorrelatedInRExpr(arm.cond, bound, ctes, cost); err != nil {
			return err
		}
		if err := db.foldUncorrelatedInRExpr(arm.result, bound, ctes, cost); err != nil {
			return err
		}
	}
	if e.caseEls != nil {
		if err := db.foldUncorrelatedInRExpr(e.caseEls, bound, ctes, cost); err != nil {
			return err
		}
	}
	for _, a := range e.sargs {
		if err := db.foldUncorrelatedInRExpr(a, bound, ctes, cost); err != nil {
			return err
		}
	}
	for _, b := range subscriptBounds(e) {
		if err := db.foldUncorrelatedInRExpr(b, bound, ctes, cost); err != nil {
			return err
		}
	}
	return nil
}

// queryPlanReferencesOuter reports whether a plan references any scope STRICTLY OUTSIDE itself —
// i.e. it is correlated (spec/design/grammar.md §26). depth is how many nested-subquery frames we
// have descended INTO this plan (0 = its own clauses); an reOuterColumn at level points above iff
// level > depth. The fold pass calls it with depth 0 on a subquery's sub-plan to fold (uncorrelated)
// or leave (correlated) it.
func queryPlanReferencesOuter(plan *queryPlan, depth int) bool {
	if plan.sel != nil {
		return selectPlanReferencesOuter(plan.sel, depth)
	}
	if plan.values != nil {
		// A VALUES body's values may correlate to an enclosing query level (§42), as may a subquery
		// inside one.
		for r := range plan.values.rows {
			for c := range plan.values.rows[r] {
				if rexprReferencesOuter(plan.values.rows[r][c], depth) {
					return true
				}
			}
		}
		return false
	}
	if plan.with != nil {
		// A nested WITH adds no correlation frame: its body and its CTE bodies are planned against the
		// same enclosing scope, so each is walked at this depth (cte.md §7).
		if queryPlanReferencesOuter(&plan.with.body, depth) {
			return true
		}
		for _, p := range plan.with.bindingPlans() {
			if queryPlanReferencesOuter(p, depth) {
				return true
			}
		}
		return false
	}
	return queryPlanReferencesOuter(&plan.setop.lhs, depth) || queryPlanReferencesOuter(&plan.setop.rhs, depth)
}

func selectPlanReferencesOuter(sp *selectPlan, depth int) bool {
	for k := range sp.joins {
		if sp.joins[k].on != nil && rexprReferencesOuter(sp.joins[k].on, depth) {
			return true
		}
	}
	if sp.filter != nil && rexprReferencesOuter(sp.filter, depth) {
		return true
	}
	if sp.having != nil && rexprReferencesOuter(sp.having, depth) {
		return true
	}
	// Every expression an aggregate evaluates — its operand, FILTER, in-aggregate ORDER BY keys, an
	// ordered-set fraction, and a hypothetical-set aggregate's direct args and WITHIN GROUP keys — may
	// carry a correlated reference.
	for i := range sp.aggSpecs {
		s := &sp.aggSpecs[i]
		if s.operand != nil && rexprReferencesOuter(s.operand, depth) {
			return true
		}
		if s.filter != nil && rexprReferencesOuter(s.filter, depth) {
			return true
		}
		if s.osaFrac != nil && rexprReferencesOuter(s.osaFrac, depth) {
			return true
		}
		for _, e := range s.direct {
			if rexprReferencesOuter(e, depth) {
				return true
			}
		}
		if o := s.order; o != nil {
			for _, k := range o.keys {
				if rexprReferencesOuter(k, depth) {
					return true
				}
			}
		}
		if h := s.hypo; h != nil {
			for _, e := range h.args {
				if rexprReferencesOuter(e, depth) {
					return true
				}
			}
			for _, e := range h.keys {
				if rexprReferencesOuter(e, depth) {
					return true
				}
			}
		}
	}
	// A window function's arguments (lag(x, 1, outer.col)) and a window aggregate's FILTER.
	for i := range sp.windowSpecs {
		w := &sp.windowSpecs[i]
		for _, a := range w.args {
			if rexprReferencesOuter(a, depth) {
				return true
			}
		}
		if w.filter != nil && rexprReferencesOuter(w.filter, depth) {
			return true
		}
	}
	for _, p := range sp.projections {
		if rexprReferencesOuter(p, depth) {
			return true
		}
	}
	// A materialized ORDER BY expression may itself carry a correlated reference (query.order_by_correlated):
	// a subquery whose ONLY outer reference is in its ORDER BY is still correlated and must re-execute per
	// outer row (else its OuterColumn reads an empty outer-row environment).
	for _, oe := range sp.orderExprs {
		if rexprReferencesOuter(oe, depth) {
			return true
		}
	}
	// A materialized GROUP BY key may likewise be (or contain) an enclosing-query column
	// (query.group_by_correlated): a subquery correlated only through its GROUP BY re-executes per outer row.
	for _, ge := range sp.groupExprs {
		if rexprReferencesOuter(ge, depth) {
			return true
		}
	}
	// A set-returning relation's arguments may carry a correlated reference (an implicitly-lateral
	// SRF arg sees params / outer / an earlier sibling — functions.md §10, grammar.md §44), making
	// the enclosing query correlated.
	for i := range sp.rels {
		if sp.rels[i].srf != nil {
			for _, a := range sp.rels[i].srf.args {
				if rexprReferencesOuter(a, depth) {
					return true
				}
			}
		}
		// A derived table's body may reference this query's outer: a LATERAL body is one frame deeper
		// (§44), a non-LATERAL body is planned against the enclosing scope and so shares this frame
		// (§42). Either way the enclosing item is correctly flagged correlated.
		if sp.rels[i].derived != nil && queryPlanReferencesOuter(sp.rels[i].derived, depth+derivedBodyFrame(&sp.rels[i])) {
			return true
		}
	}
	return false
}

// derivedBodyFrame is how many correlation frames a derived relation's body sits below its query: 1 for
// a correlated LATERAL body, planned against the prefix scope of earlier siblings (grammar.md §44); 0
// otherwise — a non-LATERAL body is planned against the enclosing query's scope, and an uncorrelated
// LATERAL body holds no outer reference at all (§42).
func derivedBodyFrame(rel *planRel) int {
	if rel.lateral {
		return 1
	}
	return 0
}

func rexprReferencesOuter(e *rExpr, depth int) bool {
	switch e.kind {
	case reOuterColumn:
		return e.level > depth
	case reSubquery:
		// A nested subquery's own clauses are one frame deeper; its IN lhs is at this frame.
		if e.lhs != nil && rexprReferencesOuter(e.lhs, depth) {
			return true
		}
		return queryPlanReferencesOuter(e.subPlan, depth+1)
	case reInValues:
		return rexprReferencesOuter(e.lhs, depth)
	case reInitPlan:
		// An uncorrelated subquery references nothing outside itself; only its IN lhs can.
		return e.lhs != nil && rexprReferencesOuter(e.lhs, depth)
	}
	if e.operand != nil && rexprReferencesOuter(e.operand, depth) {
		return true
	}
	if e.lhs != nil && rexprReferencesOuter(e.lhs, depth) {
		return true
	}
	if e.rhs != nil && rexprReferencesOuter(e.rhs, depth) {
		return true
	}
	for _, arm := range e.caseArms {
		if rexprReferencesOuter(arm.cond, depth) || rexprReferencesOuter(arm.result, depth) {
			return true
		}
	}
	if e.caseEls != nil && rexprReferencesOuter(e.caseEls, depth) {
		return true
	}
	for _, a := range e.sargs {
		if rexprReferencesOuter(a, depth) {
			return true
		}
	}
	for _, b := range subscriptBounds(e) {
		if rexprReferencesOuter(b, depth) {
			return true
		}
	}
	return false
}

// collectTouched marks the combined-row columns an expression STATICALLY references — the
// touched set (cost.md §3 "The touched set"; large-values.md §14). Depth bookkeeping mirrors
// rexprReferencesOuter: walking the target plan's own clauses is depth 0 (a column touches);
// inside a nested subquery a column indexes the subquery's own row (ignored) and an outer
// column with level == depth is a correlated reference back into the target scope (touches).
// Purely syntactic — a never-taken CASE branch still touches — so the set is deterministic and
// cross-core identical (a §8 contract).
func collectTouched(e *rExpr, depth int, touched []bool) {
	if e == nil {
		return
	}
	switch e.kind {
	case reColumn:
		// A reColumn index beyond the real columns is a SYNTHETIC slot (an aggregate or window
		// result, spec/design/window.md §5.1), not a table column — it touches no stored data, so
		// the bound check skips it rather than panicking.
		if depth == 0 && e.index < len(touched) {
			touched[e.index] = true
		}
		return
	case reOuterColumn:
		// A correlated reference into the scope we are collecting for (its frame is `depth` levels up).
		// The index is a slot in that target scope's combined row; bounds-checked like the reColumn case
		// (a synthetic slot beyond the real columns touches no stored data). Callers collect at the depth
		// matching the reference's level — a correlated subquery at its nesting depth, a LATERAL SRF arg
		// at depth 1 (its sibling frame — functions.md §10).
		if e.level == depth && depth > 0 && e.index < len(touched) {
			touched[e.index] = true
		}
		return
	case reSubquery, reInitPlan:
		collectTouched(e.lhs, depth, touched)
		collectTouchedPlan(e.subPlan, depth+1, touched)
		return
	case reInValues:
		collectTouched(e.lhs, depth, touched)
		return
	}
	collectTouched(e.operand, depth, touched)
	collectTouched(e.lhs, depth, touched)
	collectTouched(e.rhs, depth, touched)
	for _, arm := range e.caseArms {
		collectTouched(arm.cond, depth, touched)
		collectTouched(arm.result, depth, touched)
	}
	collectTouched(e.caseEls, depth, touched)
	for _, a := range e.sargs {
		collectTouched(a, depth, touched)
	}
	for _, b := range subscriptBounds(e) {
		collectTouched(b, depth, touched)
	}
}

// windowResultBase is the placeholder base a window query's window results carry until
// rebaseWindowResults rewrites them to inputWidth+len(windowKeys)+w (spec/design/window.md §5.1).
// Far above any real column/synthetic-slot count, and below 2^31 so it is valid on a 32-bit usize
// (the Rust wasm32 build) as well as f64-exact in the TS core. Kept identical across the three cores.
const windowResultBase = 1 << 28

// windowKeyBase is the placeholder base a materialized window-key expression (a non-column PARTITION
// BY / ORDER BY key — `PARTITION BY a + b`) carries until the rebase pass rewrites it to its real
// synthetic slot inputWidth+k (spec/design/window.md §5.1). Disjoint from windowResultBase's range,
// below 2^31 (32-bit-usize / wasm32 safe). A bare-column key is NOT materialized — it keeps its real row slot.
const windowKeyBase = 1 << 29

// groupingGsBase is the placeholder base a GROUPING(...) call carries until the rebase pass rewrites
// it to its real trailing synthetic slot len(groupKeys)+len(aggSpecs)+g (the GROUPING results follow
// the master columns + aggregate results — spec/design/aggregates.md §12). Disjoint from the window
// bases, below 2^31 (32-bit-usize / wasm32 safe). GROUPING is mutually exclusive with window functions, so its
// placeholders never coexist with the window ones in a projection.
const groupingGsBase = 1 << 30

// orderExprBase is the placeholder base a materialized ORDER BY EXPRESSION key's sort slot carries
// until it is rebased to its real trailing slot final_row_width+k (the materialized order values are
// appended after the input / window / grouped columns — grammar.md §10). Used only in the orderSlot
// idx field (a different namespace from the rExpr column bases above), but kept disjoint and below
// 2^31 (32-bit-usize / wasm32 safe) for the same reasons. A column / ordinal key keeps its real slot.
const orderExprBase = 1 << 27

// maxGroupingSets bounds a GROUP BY's total expansion (CUBE of n columns alone is 2^n). Beyond this
// the statement is aborted 54001 (statement_too_complex) — jed's structural-complexity gate (a
// deliberate divergence from PostgreSQL's per-construct "CUBE is limited to 12 elements" / 54011;
// jed bounds the total expansion instead). spec/design/aggregates.md §12.
const maxGroupingSets = 4096

// groupSetPlan is one resolved grouping set of a GROUP BY (spec/design/aggregates.md §12). A plain
// GROUP BY has exactly one; ROLLUP/CUBE/GROUPING SETS produce several. Each is bucketed independently
// over the post-WHERE rows and its groups projected into the shared synthetic row, whose first
// len(groupKeys) slots are the master grouping columns (the ordered union of all sets' columns).
type groupSetPlan struct {
	// keyCols are the flat input-row indices this set buckets on (its key, in key order). Empty = one
	// grand-total group (always emits one row, even over an empty input — the () / whole-table case).
	keyCols []int
	// slotSrc is per master grouping-column slot (length len(groupKeys)): >= 0 if this set includes
	// that column (its synthetic value is the bucket key's slotSrc[p]-th component), else -1, meaning
	// the column is not grouped in this set and its synthetic value is NULL.
	slotSrc []int
	// mask is the GROUPING() bitmask for rows from this set: bit p is set iff master slot p is NOT in
	// this set.
	mask int64
}

// groupItemSetCount is the number of grouping sets a single GROUP BY term expands to, saturating well
// below the int max so a huge CUBE cannot overflow the product before the maxGroupingSets check.
func groupItemSetCount(item *groupItem) int {
	switch item.Kind {
	case groupSet:
		return 1
	case groupRollup:
		return len(item.Groups) + 1
	case groupCube:
		if len(item.Groups) >= 20 {
			return maxGroupingSets + 1
		}
		return 1 << len(item.Groups)
	case groupGroupingSets:
		total := 0
		for i := range item.Elems {
			total += groupItemSetCount(&item.Elems[i])
			if total > maxGroupingSets {
				return maxGroupingSets + 1
			}
		}
		return total
	}
	return 1
}

// expandGroupItem expands a single GROUP BY term into its grouping sets, each a list of column Exprs
// (ROLLUP/CUBE/GROUPING SETS and nesting — spec/design/aggregates.md §12). The per-set column order
// is textual; the set order is deterministic and identical across cores (tests compare with rowsort).
func expandGroupItem(item *groupItem) [][]*exprNode {
	switch item.Kind {
	case groupSet:
		set := make([]*exprNode, len(item.Cols))
		for i := range item.Cols {
			set[i] = &item.Cols[i]
		}
		return [][]*exprNode{set}
	case groupRollup:
		// The prefixes longest-first down to the empty set — n+1 sets.
		out := make([][]*exprNode, 0, len(item.Groups)+1)
		for k := len(item.Groups); k >= 0; k-- {
			var set []*exprNode
			for i := 0; i < k; i++ {
				for j := range item.Groups[i] {
					set = append(set, &item.Groups[i][j])
				}
			}
			out = append(out, set)
		}
		return out
	case groupCube:
		// Every subset of the column groups — 2^n sets (bit i = include group i).
		n := len(item.Groups)
		out := make([][]*exprNode, 0, 1<<n)
		for mask := 0; mask < (1 << n); mask++ {
			var set []*exprNode
			for i := 0; i < n; i++ {
				if mask&(1<<i) != 0 {
					for j := range item.Groups[i] {
						set = append(set, &item.Groups[i][j])
					}
				}
			}
			out = append(out, set)
		}
		return out
	case groupGroupingSets:
		var out [][]*exprNode
		for i := range item.Elems {
			out = append(out, expandGroupItem(&item.Elems[i])...)
		}
		return out
	}
	return nil
}

// expandGroupBy expands a whole GROUP BY clause into its grouping sets: the cross-product of the
// top-level terms' expansions. An empty clause yields one empty set (the whole-table grand total).
// Aborts 54001 if the expansion exceeds maxGroupingSets (spec/design/aggregates.md §12).
func expandGroupBy(items []groupItem) ([][]*exprNode, error) {
	total := 1
	for i := range items {
		total *= groupItemSetCount(&items[i])
		if total > maxGroupingSets {
			return nil, newError(StatementTooComplex, fmt.Sprintf("too many grouping sets (the limit is %d)", maxGroupingSets))
		}
	}
	acc := [][]*exprNode{{}}
	for i := range items {
		exp := expandGroupItem(&items[i])
		next := make([][]*exprNode, 0, len(acc)*len(exp))
		for _, a := range acc {
			for _, s := range exp {
				combined := make([]*exprNode, 0, len(a)+len(s))
				combined = append(combined, a...)
				combined = append(combined, s...)
				next = append(next, combined)
			}
		}
		acc = next
	}
	return acc, nil
}

// groupKeyExpr records a general-expression GROUP BY key (`GROUP BY a + b`, aggregates.md §15): its
// canonical AST (so a matching projection / HAVING / ORDER BY expression resolves to its synthetic
// slot) and its resolved type. A key that is a column — an enclosing query's (query.group_by_correlated)
// or a virtual generated one (generated-columns.md §5.4) — is matched by which column it is (col), never
// by its text: any spelling of the column names it, and another column of the same name does not.
type groupKeyExpr struct {
	canon exprNode // unset for a column key
	ty    resolvedType
	col   *resolved
}

// same reports whether two expression keys are one key: the same column, or equal expressions.
func (a *groupKeyExpr) same(b *groupKeyExpr) bool {
	if a.col != nil || b.col != nil {
		return a.col != nil && b.col != nil && *a.col == *b.col
	}
	return exprEqual(a.canon, b.canon)
}

// matchGroupColumn reports whether column r is an expression GROUP BY key in this aggregate context,
// returning that group's master position and type.
func matchGroupColumn(ag *aggCtx, r resolved) (int, resolvedType, bool) {
	if ag == nil {
		return 0, resolvedType{}, false
	}
	for p, gk := range ag.groupKeyExprs {
		if gk != nil && gk.col != nil && *gk.col == r {
			return p, gk.ty, true
		}
	}
	return 0, resolvedType{}, false
}

// groupKeyResolved is the resolution of one GROUP BY grouping term (aggregates.md §15): either an
// input COLUMN at a flat row index (isColumn, index), or a general EXPRESSION to materialize
// (node + ty + canonical AST). Mirrors Rust's GroupKeyResolved enum.
type groupKeyResolved struct {
	isColumn bool
	index    int    // valid when isColumn
	node     *rExpr // valid when !isColumn — the materialized expression
	ty       resolvedType
	canon    exprNode // the canonical AST of an expression that is no column, for projection matching
	// col is the column a materialized key is: an enclosing query's, or a virtual generated one.
	col *resolved
}

// derivation is an expression key's collation derivation (spec/design/collation.md §1).
func (g *groupKeyResolved) derivation(s *scope) (deriv, error) {
	if g.col != nil {
		return catColumnDeriv(s.columnOf(*g.col)), nil
	}
	return deriveCollation(s, g.canon)
}

// resolveGroupTerm resolves one GROUP BY grouping term to a column or a materialized expression
// (aggregates.md §15). Classifies the term: a bare integer literal is a select-list ORDINAL (1-based;
// out of range 42P10) whose target select item is then resolved as a term; otherwise it is a column
// / alias / general expression (resolveGroupNamed).
func resolveGroupTerm(s *scope, term exprNode, outputs *outputColumns, params *paramTypes) (groupKeyResolved, error) {
	// Only a *bare* integer literal is an ordinal — `GROUP BY 1`; `GROUP BY 1 + 1` is a constant
	// expression (PG). The parser folds a unary minus into the value, so a negative is just out of
	// range. The position counts the expanded output columns (grammar.md §8).
	if term.Kind == exprLiteral && term.Literal != nil && term.Literal.Kind == literalInt {
		c, err := outputs.at(term.Literal.Int, "GROUP BY")
		if err != nil {
			return groupKeyResolved{}, err
		}
		return resolveGroupOutput(s, c, params)
	}
	return resolveGroupNamed(s, term, outputs, params)
}

// resolveGroupOutput groups by an output column: a star's column directly, an item as a grouping
// expression. A column of an enclosing query's relation is an expression too (query.group_by_correlated).
func resolveGroupOutput(s *scope, c *outputColumn, params *paramTypes) (groupKeyResolved, error) {
	if !c.star {
		return resolveGroupExpr(s, c.item.Expr, params)
	}
	return resolveGroupColumn(s, c.ref, c.name)
}

// resolveGroupColumn groups by the column r. An enclosing-query column is a per-evaluation constant,
// materialized as an expression key (query.group_by_correlated, grammar.md §26), and so is a virtual
// generated column, which groups by its expansion (generated-columns.md §5.4).
func resolveGroupColumn(s *scope, r resolved, name string) (groupKeyResolved, error) {
	if r.level == 0 && !r.layered && !isVirtualAt(s, r.index) {
		return groupKeyResolved{isColumn: true, index: r.index}, nil
	}
	node, ty, err := resolveColumnRef(s, &aggCtx{}, r, name)
	if err != nil {
		return groupKeyResolved{}, err
	}
	return groupKeyResolved{node: node, ty: ty, col: &r}, nil
}

// resolveGroupNamed resolves a non-ordinal grouping term: a bare/qualified column, an output alias,
// or a general expression (aggregates.md §15). A bare name resolves an INPUT column FIRST, then —
// only if there is no such column — an output alias (PG's rule, the opposite of ORDER BY's
// output-first rule).
func resolveGroupNamed(s *scope, term exprNode, outputs *outputColumns, params *paramTypes) (groupKeyResolved, error) {
	switch term.Kind {
	case exprColumn:
		r, err := s.resolveBareAt(term.Column, term.Pos)
		if err != nil {
			// No input column of this name: try an output alias (`SELECT a+b AS s … GROUP BY s`). If
			// none matches either, propagate the original 42703.
			if se, ok := err.(*EngineError); ok && se.State == UndefinedColumn {
				matched, merr := outputs.named(term.Column)
				if merr != nil {
					return groupKeyResolved{}, merr
				}
				if matched != nil {
					return resolveGroupOutput(s, matched, params)
				}
				// A whole-row reference groups by the record value (grammar.md §15).
				if s.isRecordWholeRow(term.Column) {
					return resolveGroupExpr(s, term, params)
				}
			}
			return groupKeyResolved{}, err
		}
		return resolveGroupColumn(s, r, term.Column)
	case exprQualifiedColumn, exprFieldAccess:
		r, ok, err := s.columnRefAt(&term)
		if err != nil {
			return groupKeyResolved{}, err
		}
		if !ok {
			return resolveGroupExpr(s, term, params)
		}
		return resolveGroupColumn(s, r, s.columnOf(r).Name)
	default:
		return resolveGroupExpr(s, term, params)
	}
}

// resolveGroupExpr resolves a grouping expression (the target of an ordinal/alias, or a general
// `GROUP BY a+b`). A column stays that column (resolveGroupColumn, so the projection's column path
// matches it); anything else is MATERIALIZED — resolved against the input row with aggregates
// forbidden (an aggregate in GROUP BY is 42803), its canonical AST kept for projection matching
// (aggregates.md §15).
func resolveGroupExpr(s *scope, e exprNode, params *paramTypes) (groupKeyResolved, error) {
	if r, ok, err := s.columnRef(&e); ok && err == nil {
		return resolveGroupColumn(s, r, s.columnOf(r).Name)
	}
	sub := &aggCtx{collecting: false}
	node, ty, err := resolve(s, e, nil, sub, params)
	if err != nil {
		return groupKeyResolved{}, err
	}
	return groupKeyResolved{node: node, ty: ty, canon: e}, nil
}

// matchGroupExpr reports whether e structurally matches a general-expression GROUP BY key in this
// aggregate context (a column key is matchGroupColumn's); if so it returns that group's synthetic key
// slot (its master position) and resolved type (aggregates.md §15). Only fires in a collecting context with groupKeyExprs; an
// aggregate operand / FILTER resolves under Forbidden (no groupKeyExprs), so a grouping expression
// there is correctly NOT remapped (it is a per-row value, not the group key).
func matchGroupExpr(ag *aggCtx, e exprNode) (int, resolvedType, bool) {
	if ag == nil {
		return 0, resolvedType{}, false
	}
	for p, gk := range ag.groupKeyExprs {
		if gk != nil && gk.col == nil && exprEqual(gk.canon, e) {
			return p, gk.ty, true
		}
	}
	return 0, resolvedType{}, false
}

// groupingValue computes a GROUPING(args) result for a group from the grouping set whose mask is
// given: bit (k-1-j) of the result is bit positions[j] of mask (spec/design/aggregates.md §12).
func groupingValue(positions []int, mask int64) int64 {
	k := len(positions)
	var r int64
	for j, p := range positions {
		bit := (mask >> uint(p)) & 1
		r |= bit << uint(k-1-j)
	}
	return r
}

// rebasePlaceholderCols rewrites placeholder column slots in [from, 2·from) — a window-result
// (windowResultBase+w), a materialized window-key (windowKeyBase+k), or a GROUPING() (groupingGsBase+g)
// placeholder — to their real synthetic slot target+(slot-from), once the grouped/windowed row layout
// is final (spec/design/window.md §5.1, aggregates.md §12/§21). During resolution a window result of
// index w is assigned the placeholder windowResultBase+w, because its real slot
// len(groupKeys)+len(aggSpecs)+w is unknown until every aggregate (including any nested in a later
// window argument or HAVING) has been collected. Each placeholder base is 2× the previous (1<<28,
// 1<<29, 1<<30) and a base's placeholder count is far below that gap, so bounding the rewrite to
// [from, 2·from) keeps the bases isolated — a window-result rebase no longer clobbers a GROUPING()
// placeholder (the two now COEXIST in a GROUPING SETS + window query — aggregates.md §21). It descends
// into a subquery's lhs (current row space) but NOT its plan (those columns index the subquery's own
// rows; a nested grouped+window plan was already rebased when it was built).
func rebasePlaceholderCols(e *rExpr, from, target int) {
	if e == nil {
		return
	}
	switch e.kind {
	case reColumn:
		if e.index >= from && e.index < from*2 {
			e.index = target + (e.index - from)
		}
		return
	case reOuterColumn:
		return
	case reSubquery, reInitPlan:
		rebasePlaceholderCols(e.lhs, from, target) // current row space only; not subPlan
		return
	case reInValues:
		rebasePlaceholderCols(e.lhs, from, target)
		return
	}
	rebasePlaceholderCols(e.operand, from, target)
	rebasePlaceholderCols(e.lhs, from, target)
	rebasePlaceholderCols(e.rhs, from, target)
	for _, arm := range e.caseArms {
		rebasePlaceholderCols(arm.cond, from, target)
		rebasePlaceholderCols(arm.result, from, target)
	}
	rebasePlaceholderCols(e.caseEls, from, target)
	for _, a := range e.sargs {
		rebasePlaceholderCols(a, from, target)
	}
	for _, b := range subscriptBounds(e) {
		rebasePlaceholderCols(b, from, target)
	}
}

// collectTouchedPlan walks a nested plan's expression surfaces for outer references back into
// the target scope — the same five surfaces selectPlanReferencesOuter checks (slot lists like
// group keys / ORDER BY index the nested plan's own rows and can never reach outward).
func collectTouchedPlan(plan *queryPlan, depth int, touched []bool) {
	if plan == nil {
		return
	}
	if plan.sel != nil {
		sp := plan.sel
		for k := range sp.joins {
			collectTouched(sp.joins[k].on, depth, touched)
		}
		collectTouched(sp.filter, depth, touched)
		collectTouched(sp.having, depth, touched)
		for i := range sp.aggSpecs {
			s := &sp.aggSpecs[i]
			collectTouched(s.operand, depth, touched)
			collectTouched(s.filter, depth, touched)
			collectTouched(s.osaFrac, depth, touched)
			for _, e := range s.direct {
				collectTouched(e, depth, touched)
			}
			if o := s.order; o != nil {
				for _, k := range o.keys {
					collectTouched(k, depth, touched)
				}
			}
			if h := s.hypo; h != nil {
				for _, e := range h.args {
					collectTouched(e, depth, touched)
				}
				for _, e := range h.keys {
					collectTouched(e, depth, touched)
				}
			}
		}
		// A window function's arguments and a window aggregate's FILTER.
		for i := range sp.windowSpecs {
			for _, a := range sp.windowSpecs[i].args {
				collectTouched(a, depth, touched)
			}
			collectTouched(sp.windowSpecs[i].filter, depth, touched)
		}
		for _, p := range sp.projections {
			collectTouched(p, depth, touched)
		}
		// A materialized ORDER BY expression and a set-returning relation's args / a LATERAL derived
		// body can each carry a correlated reference back into the target scope (the same surfaces
		// selectPlanReferencesOuter checks — query.order_by_correlated, functions.md §10, grammar.md
		// §44). collectTouchedPlan MUST cover every surface that function does, or an outer column read
		// only through one of them is left unfetched by the lazy/masked scan (large-values.md §14) and
		// the correlated subquery re-executes against NULL — a memory-vs-disk divergence.
		for _, oe := range sp.orderExprs {
			collectTouched(oe, depth, touched)
		}
		for _, ge := range sp.groupExprs {
			collectTouched(ge, depth, touched)
		}
		for i := range sp.rels {
			if sp.rels[i].srf != nil {
				for _, a := range sp.rels[i].srf.args {
					collectTouched(a, depth, touched)
				}
			}
			if sp.rels[i].derived != nil {
				collectTouchedPlan(sp.rels[i].derived, depth+derivedBodyFrame(&sp.rels[i]), touched)
			}
		}
	}
	if plan.values != nil {
		for r := range plan.values.rows {
			for c := range plan.values.rows[r] {
				collectTouched(plan.values.rows[r][c], depth, touched)
			}
		}
	}
	if plan.setop != nil {
		collectTouchedPlan(&plan.setop.lhs, depth, touched)
		collectTouchedPlan(&plan.setop.rhs, depth, touched)
	}
	if plan.with != nil {
		// A nested WITH's correlated references live in its body and its CTE bodies, all planned
		// against the same enclosing scope; recurse into each at the same depth (cte.md §7).
		collectTouchedPlan(&plan.with.body, depth, touched)
		for _, p := range plan.with.bindingPlans() {
			collectTouchedPlan(p, depth, touched)
		}
	}
}

// inMembership is three-valued `lhs IN (list)` membership (spec/design/grammar.md §26), charging
// one operator_eval per element compared. An EMPTY list is `negated` (x IN () = FALSE, x NOT IN ()
// = TRUE) independent of lv. Otherwise: a positive match -> TRUE; else a NULL element (or NULL lv)
// -> NULL; else FALSE. NOT IN is the Kleene negation. Shared by reInValues and the correlated
// reSubquery/sqIn eval.
func inMembership(lv Value, list []Value, negated bool, m *costMeter) (Value, error) {
	if len(list) == 0 {
		return BoolValue(negated), nil
	}
	anyNull := false
	for _, v := range list {
		m.Charge(costs.OperatorEval)
		// Each element comparison over a decimal pair charges its size-scaled decimal_work
		// (spec/design/cost.md §3 "decimal_work"), like a compare node.
		m.Charge(costs.DecimalWork * (decimalCmpWork(lv, v) - 1))
		if err := m.Step(); err != nil {
			return Value{}, err
		}
		switch lv.eq3(v) {
		case tvTrue:
			return BoolValue(!negated), nil
		case tvUnknown:
			anyNull = true
		}
	}
	if anyNull {
		return NullValue(), nil
	}
	return BoolValue(negated), nil
}

// widthBucketArray is width_bucket(operand, thresholds) (array-functions.md §14) — PostgreSQL's
// width_bucket_array ported step for step. Both arguments are non-NULL here (the node is strict). A
// multidimensional array is 2202E and a NULL element 22004 (checked in that order, before any search,
// as PG does). Then the binary search over the thresholds (ASSUMED sorted ascending — not checked, so
// an unsorted array yields whatever the search lands on, exactly as in PG): mid = (left+right)/2;
// operand < thresholds[mid] moves right to mid, else left to mid+1; the result is the final left —
// the number of thresholds <= operand. A NaN float operand sorts at or above every threshold, so it
// returns the element count without searching (PG's float8 shortcut). Each search step charges one
// operator_eval plus the size-scaled work of the comparison, guarded — collate per code point of a
// collated text pair, else decimal_work / varlen_compare — metered like an explicit `<` (the
// GREATEST/LEAST rule, cost.md §3).
func widthBucketArray(operand, thresholds Value, collation *compiledCollation, m *costMeter) (Value, error) {
	arr := thresholds.arrayVal()
	if len(arr.Dims) > 1 {
		return Value{}, newError(ArraySubscriptError, "thresholds must be one-dimensional array")
	}
	for _, e := range arr.Elements {
		if e.kind == ValNull {
			return Value{}, newError(NullValueNotAllowed, "thresholds array must not contain NULLs")
		}
	}
	left, right := 0, len(arr.Elements)
	if (operand.kind == ValFloat32 && math.IsNaN(float64(operand.f32()))) ||
		(operand.kind == ValFloat64 && math.IsNaN(operand.f64())) {
		return IntValue(int64(right)), nil
	}
	for left < right {
		mid := (left + right) / 2
		t := arr.Elements[mid]
		m.Charge(costs.OperatorEval)
		// A bpchar operand compares its stripped value (bpchar.md §4).
		xs, ys, strs := stringPair(operand, t)
		collated := collation != nil && strs
		if collated {
			m.Charge(costs.Collate * int64(utf8.RuneCountInString(xs)+utf8.RuneCountInString(ys)))
		} else {
			m.Charge(costs.DecimalWork * (decimalCmpWork(operand, t) - 1))
			m.Charge(costs.VarlenCompare * (varlenCompareWork(operand, t) - 1))
		}
		if err := m.Step(); err != nil {
			return Value{}, err
		}
		var c int
		switch {
		case collated:
			var err error
			if c, err = collatedCmp(collation, xs, ys); err != nil {
				return Value{}, err
			}
		case operand.kind == ValInt && t.kind == ValDecimal:
			c = decimalFromInt64(operand.num).Cmp(*t.decimal())
		case operand.kind == ValDecimal && t.kind == ValInt:
			c = operand.decimal().Cmp(decimalFromInt64(t.num))
		case operand.kind == ValFloat32 && t.kind == ValFloat64:
			c = floatTotalCmp(float64(operand.f32()), t.f64())
		case operand.kind == ValFloat64 && t.kind == ValFloat32:
			c = floatTotalCmp(operand.f64(), float64(t.f32()))
		default:
			c = valueCmp(operand, t)
		}
		if c < 0 {
			right = mid
		} else {
			left = mid + 1
		}
	}
	return IntValue(int64(left)), nil
}

// quantifiedMembership is the three-valued membership fold for `lhs op ANY/ALL(array)`
// (array-functions.md §11), the generalization of inMembership to all five comparison operators and
// both quantifiers. A NULL array → NULL; otherwise, over the flattened elements, ANY/SOME (all=false)
// is the OR-fold (TRUE if any `lhs op e` is TRUE, else NULL if any is NULL, else FALSE; empty →
// FALSE) and ALL (all=true) the AND-fold (FALSE if any is FALSE, else NULL if any is NULL, else TRUE;
// empty → TRUE). Each element comparison charges one operator_eval (+ size-scaled decimal_work),
// exactly like inMembership, so max_cost bounds the walk (54P01).
//
// rowWise is the folded ROW-VALUED subquery form (grammar.md §26): each element compares by the
// row-constructor 3VL (rowCmp3) rather than quantifiedCmp3's composite total order.
//
// collation (non-nil) is the comparison collation of a text / text[] quantifier
// (spec/design/collation.md §1 "IN / ANY / ALL"): an ORDERING comparison of two text (or text[])
// values sorts by it, charging collate per code point exactly like a collated reCompare.
func quantifiedMembership(op binaryOp, all, rowWise bool, lv Value, list []Value, collation *compiledCollation, m *costMeter) (Value, error) {
	anyNull := false
	for _, e := range list {
		m.Charge(costs.OperatorEval)
		m.Charge(costs.DecimalWork * (decimalCmpWork(lv, e) - 1))
		if err := m.Step(); err != nil {
			return Value{}, err
		}
		var tv threeValued
		if xs, ys, strs := stringPair(lv, e); collation != nil && (op == opLt || op == opGt || op == opLe || op == opGe) &&
			strs {
			m.Charge(costs.Collate * int64(utf8.RuneCountInString(xs)+utf8.RuneCountInString(ys)))
			if err := m.Step(); err != nil {
				return Value{}, err
			}
			c, err := collatedCmp(collation, xs, ys)
			if err != nil {
				return Value{}, err
			}
			var res bool
			switch op {
			case opLt:
				res = c < 0
			case opGt:
				res = c > 0
			case opLe:
				res = c <= 0
			default: // OpGe
				res = c >= 0
			}
			tv = tvFalse
			if res {
				tv = tvTrue
			}
		} else if collation != nil && (op == opLt || op == opGt || op == opLe || op == opGe) &&
			lv.kind == ValArray && e.kind == ValArray {
			// Two text[] values (an array-valued `x op ANY/ALL (SELECT …)`) walk their element pairs
			// under the collation, charging collate per compared pair (collation.md §11).
			c, err := collatedArrayCmp(collation, lv.arrayVal(), e.arrayVal(), m)
			if err != nil {
				return Value{}, err
			}
			var res bool
			switch op {
			case opLt:
				res = c < 0
			case opGt:
				res = c > 0
			case opLe:
				res = c <= 0
			default: // OpGe
				res = c >= 0
			}
			tv = tvFalse
			if res {
				tv = tvTrue
			}
		} else if rowWise {
			tv = rowCmp3(op, lv, e)
		} else {
			tv = quantifiedCmp3(op, lv, e)
		}
		switch tv {
		case tvTrue:
			// ANY short-circuits TRUE; ALL keeps going (TRUE is its neutral element).
			if !all {
				return BoolValue(true), nil
			}
		case tvFalse:
			// ALL short-circuits FALSE; ANY keeps going (FALSE is its neutral element).
			if all {
				return BoolValue(false), nil
			}
		case tvUnknown:
			anyNull = true
		}
	}
	// Drained without a short-circuit: a NULL seen → UNKNOWN; else the quantifier's identity (ALL →
	// TRUE, ANY → FALSE — also the empty-array result).
	if anyNull {
		return NullValue(), nil
	}
	return BoolValue(all), nil
}

// rowCmp3 is the row-constructor three-valued comparison `x op e` (composite.md §5): the same
// Eq3/Lt3/Gt3 decomposition reCompare evaluates, so a NULL field at the deciding position is
// UNKNOWN (PostgreSQL's row comparison against a subquery row).
func rowCmp3(op binaryOp, x, e Value) threeValued {
	switch op {
	case opEq:
		return x.eq3(e)
	case opNe:
		return not3(x.eq3(e))
	case opLt:
		return x.lt3(e)
	case opGt:
		return x.gt3(e)
	case opLe:
		return or3(x.lt3(e), x.eq3(e))
	default: // OpGe
		return or3(x.gt3(e), x.eq3(e))
	}
}

// quantifiedCmp3 is the per-element three-valued comparison `lhs op e` for a quantified node,
// normalizing a mixed-width float pair to f64 first (the resolver admits f32 vs f64,
// matching reCompare's promote — here the array elements are runtime values, so the widen happens per
// element). Bottoms out in the value module's Eq3/Lt3/Gt3 kernels.
//
// A composite operand pair routes through the composite TOTAL ORDER (valueCmp), NOT the bare-ROW 3VL
// Eq3/Lt3/Gt3 (array-functions.md §13): PostgreSQL's = ANY(addr[]) dispatches on the composite =
// operator = record_eq, which is DEFINITE with NULL fields comparable (ROW('a',NULL)::addr =
// ANY(ARRAY[ROW('a',NULL)::addr]) is TRUE), the same total order array_eq / @> already use for
// composite elements (array.md §5). A whole-element NULL is still UNKNOWN — the operator stays strict
// at the value level — so the resolver-guaranteed same-type pair is composite-vs-composite or
// composite-vs-NULL.
func quantifiedCmp3(op binaryOp, x, e Value) threeValued {
	if x.kind == ValComposite || e.kind == ValComposite {
		if x.kind == ValNull || e.kind == ValNull {
			return tvUnknown
		}
		ord := valueCmp(x, e)
		var matched bool
		switch op {
		case opEq:
			matched = ord == 0
		case opNe:
			matched = ord != 0
		case opLt:
			matched = ord < 0
		case opGt:
			matched = ord > 0
		case opLe:
			matched = ord <= 0
		default: // OpGe
			matched = ord >= 0
		}
		if matched {
			return tvTrue
		}
		return tvFalse
	}
	if x.kind == ValFloat32 && e.kind == ValFloat64 {
		x = Float64Value(float64(x.f32()))
	} else if x.kind == ValFloat64 && e.kind == ValFloat32 {
		e = Float64Value(float64(e.f32()))
	}
	switch op {
	case opEq:
		return x.eq3(e)
	case opNe:
		return not3(x.eq3(e))
	case opLt:
		return x.lt3(e)
	case opGt:
		return x.gt3(e)
	case opLe:
		return or3(x.lt3(e), x.eq3(e))
	default: // OpGe
		return or3(x.gt3(e), x.eq3(e))
	}
}

// subqueryRowValue is the value one subquery body row contributes (§26): its single column, or —
// for a ROW-VALUED subquery — all of its columns packaged as one anonymous composite.
func subqueryRowValue(row storedRow, rowValued bool) Value {
	if rowValued {
		return CompositeValue(row)
	}
	return row[0]
}

// valueToRExpr builds the constant rExpr for a folded subquery value (§26). The static type is
// carried separately (the node's Type), so a NULL value here is just reConstNull.
func valueToRExpr(v Value) *rExpr {
	switch v.kind {
	case ValInt:
		return &rExpr{kind: reConstInt, cInt: v.num, result: scalarNone}
	case ValFloat32:
		return &rExpr{kind: reConstFloat32, cFloat: float64(v.f32())}
	case ValFloat64:
		return &rExpr{kind: reConstFloat64, cFloat: v.f64()}
	case ValBool:
		return &rExpr{kind: reConstBool, cBool: v.boolVal()}
	case ValText:
		return &rExpr{kind: reConstText, cText: v.str()}
	case ValBpchar:
		return &rExpr{kind: reConstBpchar, cText: v.str()}
	case ValDecimal:
		return &rExpr{kind: reConstDecimal, cDec: *v.decimal()}
	case ValTimestamp:
		return &rExpr{kind: reConstTimestamp, cInt: v.num}
	case ValTimestamptz:
		return &rExpr{kind: reConstTimestamptz, cInt: v.num}
	case ValDate:
		return &rExpr{kind: reConstDate, cInt: v.num}
	case ValTime:
		return &rExpr{kind: reConstTime, cInt: v.num}
	case ValInterval:
		return &rExpr{kind: reConstInterval, cIv: v.interval()}
	case ValComposite:
		// A folded composite value rebuilds as a ROW(...) of its per-field constant nodes
		// (spec/design/composite.md), so the recursive structure round-trips.
		nodes := make([]*rExpr, len(*v.composite()))
		for i, f := range *v.composite() {
			nodes[i] = valueToRExpr(f)
		}
		return &rExpr{kind: reRow, sargs: nodes}
	case ValArray:
		// A folded array constant — preserve its full shape (dims/lbounds) in a const node.
		return &rExpr{kind: reConstArray, cArray: v.arrayVal()}
	case ValRange:
		// A folded range constant (already canonical).
		return &rExpr{kind: reConstRange, cRange: v.rangeVal()}
	case ValJSON:
		return &rExpr{kind: reConstJson, cText: v.str()}
	case ValJSONPath:
		return &rExpr{kind: reConstJsonPath, cText: v.str()}
	case ValJSONB:
		return &rExpr{kind: reConstJsonb, cJsonb: v.jsonb()}
	case ValEnum:
		return &rExpr{kind: reConstEnum, cEnum: v.enumLabel()}
	case ValHost:
		return &rExpr{kind: reConstHost, cHost: v}
	default: // ValNull
		return &rExpr{kind: reConstNull}
	}
}

// bufferedColumns returns, per relation, the touched columns whose large text, bytea, or json values
// the eager lane's relation buffer keeps by reference (large-values.md §16): every touched column but
// the key columns the lane reads without evaluating — a bare grouping, ORDER BY, or window PARTITION
// BY / ORDER BY slot; over more than one relation, every column an ON clause or the WHERE references,
// which covers the join keys; and every column a nested subquery or LATERAL derived body reads
// (markNestedReads). A nil entry keeps nothing by reference.
func bufferedColumns(plan *selectPlan) [][]bool {
	total := 0
	for _, rel := range plan.rels {
		total += rel.colCount
	}
	key := make([]bool, total)
	mark := func(slot int) {
		if slot < total {
			key[slot] = true
		}
	}
	if plan.isAgg {
		for _, gk := range plan.groupKeys {
			mark(gk)
		}
		for _, set := range plan.groupSets {
			for _, gk := range set.keyCols {
				mark(gk)
			}
		}
	} else {
		for _, o := range plan.order {
			mark(o.idx)
		}
		for _, spec := range plan.windowSpecs {
			for _, pk := range spec.partition {
				mark(pk)
			}
			for _, o := range spec.order {
				mark(o.idx)
			}
		}
	}
	if len(plan.rels) > 1 {
		collectTouched(plan.filter, 0, key)
		for k := range plan.joins {
			collectTouched(plan.joins[k].on, 0, key)
		}
	}
	markNestedReads(plan, key)
	out := make([][]bool, len(plan.rels))
	for ri, rel := range plan.rels {
		touched := plan.relMasks[ri]
		var buffer []bool
		for c := range touched {
			if touched[c] && !key[rel.offset+c] {
				if buffer == nil {
					buffer = make([]bool, len(touched))
				}
				buffer[c] = true
			}
		}
		out[ri] = buffer
	}
	return out
}

// markNestedReads marks the columns of plan's frame that a nested subquery or a LATERAL derived
// body reads. Those plans read an outer value into their own scan bounds without evaluating it, so
// such a column is a key column (large-values.md §16). The expressions walked are collectTouchedPlan's.
func markNestedReads(sp *selectPlan, key []bool) {
	var walk func(e *rExpr)
	walk = func(e *rExpr) {
		if e == nil {
			return
		}
		if e.kind == reSubquery || e.kind == reInitPlan {
			walk(e.lhs)
			collectTouchedPlan(e.subPlan, 1, key)
			return
		}
		for _, c := range rexprChildren(e) {
			walk(c)
		}
	}
	for k := range sp.joins {
		walk(sp.joins[k].on)
	}
	walk(sp.filter)
	walk(sp.having)
	for i := range sp.aggSpecs {
		s := &sp.aggSpecs[i]
		walk(s.operand)
		walk(s.filter)
		walk(s.osaFrac)
		for _, e := range s.direct {
			walk(e)
		}
		if o := s.order; o != nil {
			for _, k := range o.keys {
				walk(k)
			}
		}
		if h := s.hypo; h != nil {
			for _, e := range h.args {
				walk(e)
			}
			for _, e := range h.keys {
				walk(e)
			}
		}
	}
	for i := range sp.windowSpecs {
		for _, a := range sp.windowSpecs[i].args {
			walk(a)
		}
		walk(sp.windowSpecs[i].filter)
	}
	for _, p := range sp.projections {
		walk(p)
	}
	for _, oe := range sp.orderExprs {
		walk(oe)
	}
	for _, ge := range sp.groupExprs {
		walk(ge)
	}
	for i := range sp.rels {
		if sp.rels[i].srf != nil {
			for _, a := range sp.rels[i].srf.args {
				walk(a)
			}
		}
		if sp.rels[i].derived != nil && sp.rels[i].lateral {
			collectTouchedPlan(sp.rels[i].derived, 1, key)
		}
	}
}

// distinctRowKey encodes a projected row into a collision-free string key for DISTINCT
// dedup. Each field carries a type tag (n/i/b) and a payload, joined by a separator that
// no field can contain, so e.g. (1,23) and (12,3) do not collide (spec/design/grammar.md
// §11). NULL == NULL falls out (both encode to "n"), matching the NULL-safe DISTINCT rule.
// In-memory dedup and grouping use the same encoding as a rowKey (makeRowKey), which does not copy
// long string values; this flat form is for a spilled state map's scratch table.
func distinctRowKey(row []Value) string {
	return makeRowKey(row).String()
}

// writeRowKey appends row's distinctRowKey encoding to b.
func writeRowKey(b *rowKeyBuilder, row []Value) {
	for i, v := range row {
		if i > 0 {
			b.WriteByte('|')
		}
		if v.kind == ValHost {
			if c, ok := v.hostCarried(); ok {
				// A float, decimal, interval or jsonb class's value keys as its class's built-in
				// value (one host type per column).
				v = c
			}
		}
		switch v.kind {
		case ValNull:
			b.WriteByte('n')
		case ValInt:
			b.WriteByte('i')
			b.WriteString(strconv.FormatInt(v.num, 10))
		case ValBool:
			b.WriteByte('b')
			if v.boolVal() {
				b.WriteByte('1')
			} else {
				b.WriteByte('0')
			}
		case ValText:
			// Length-prefix the content so the separator byte cannot be confused with a
			// text value that contains it (the value bytes are arbitrary UTF-8).
			b.WriteByte('t')
			b.WriteString(strconv.Itoa(len(v.str())))
			b.WriteByte(':')
			b.writeBody(v.str())
		case ValBpchar:
			// A bpchar keys its value with the trailing spaces stripped (bpchar.md §2), under a
			// distinct 'h' tag: 'a' and 'a  ' share a bucket.
			t := bpcharTrim(v.str())
			b.WriteByte('h')
			b.WriteString(strconv.Itoa(len(t)))
			b.WriteByte(':')
			b.writeBody(t)
		case ValDecimal:
			// Value-canonical key so 1.5 and 1.50 collapse to one DISTINCT bucket
			// (spec/design/decimal.md §5).
			b.WriteByte('d')
			b.WriteString(v.decimal().canonicalString())
		case ValHost:
			body, isBody := v.ref.(string)
			if !isBody {
				// An integer-class host value keys by its integer (one host type per column).
				b.WriteByte('h')
				b.WriteString(strconv.FormatInt(v.num, 10))
				break
			}
			if v.num > lastBodyPreloadedID {
				if k, ok := hostKeyBytes(v); ok {
					// A custom-key value groups by its key (host-types.md §2.3).
					b.WriteByte('k')
					b.WriteString(strconv.Itoa(len(k)))
					b.WriteByte(':')
					b.writeBody(string(k))
					break
				}
			}
			// Length-prefix the body (bytea's raw bytes among them; a distinct 'y' tag, so a body
			// never collides with a text value of the same bytes). Only values of one type share a
			// column.
			b.WriteByte('y')
			b.WriteString(strconv.Itoa(len(body)))
			b.WriteByte(':')
			b.writeBody(body)
		case ValTimestamp:
			// The i64 microsecond instant (held in Int), under a distinct 's' tag. Two literals
			// for the same instant (e.g. 12:00:00 and 12:00:00.0) share the int, so they bucket
			// together; the infinity sentinels are ordinary int values with their own buckets.
			b.WriteByte('s')
			b.WriteString(strconv.FormatInt(v.num, 10))
		case ValTimestamptz:
			// The i64 UTC-instant micros (held in Int), under a distinct 'z' tag: offsets are
			// already normalized to UTC at parse, so +00 and +05-of-the-same-instant bucket together.
			b.WriteByte('z')
			b.WriteString(strconv.FormatInt(v.num, 10))
		case ValDate:
			// The i32 day count (held in Int), under a distinct 'd' tag.
			b.WriteByte('d')
			b.WriteString(strconv.FormatInt(v.num, 10))
		case ValTime:
			// The i64 µs since midnight (held in Int), under a distinct 'T' tag.
			b.WriteByte('T')
			b.WriteString(strconv.FormatInt(v.num, 10))
		case ValInterval:
			// The canonical 128-bit span as a decimal string, under a distinct 'v' tag, so
			// span-equal intervals ('1 mon' / '30 days' / '720:00:00') collapse to one DISTINCT/
			// GROUP BY bucket while each value still renders its own fields (spec/design/interval.md §2).
			b.WriteByte('v')
			b.WriteString(v.interval().span().String())
		case ValFloat32, ValFloat64:
			// Float DISTINCT / GROUP BY uses the §3 total order's equivalence classes: -0 → +0 and
			// ALL NaNs collapse to one bucket (spec/design/float.md §3). Key on the CANONICAL form —
			// a canonical NaN pattern, and +0 for ±0 — so -0/+0 and any two NaNs share a bucket. A
			// distinct 'f' tag (a column is one float width, so the width need not enter the key).
			b.WriteByte('f')
			b.WriteString(floatCanonicalKey(v.asF64()))
		case ValComposite:
			// A composite keys structurally (spec/design/composite.md §2/§5): the field count under a
			// distinct 'c' tag, then each field's own key recursively. NULL fields key as 'n' (the
			// value-level structural equality, like decimal/interval), so two composites with the same
			// field values share a DISTINCT/GROUP BY bucket; a nested composite recurses.
			b.WriteByte('c')
			b.WriteString(strconv.Itoa(len(*v.composite())))
			b.WriteByte(':')
			writeRowKey(b, *v.composite())
		case ValArray:
			// An array keys structurally INCLUDING its shape (spec/design/array.md §5): the
			// dims and lower bounds (so [2:4]={1,2,3} and {1,2,3} bucket apart — array_eq considers
			// them), then each element's own key recursively. NULL elements key as 'n' (btree
			// equality — NULLs mutually equal), so structurally-equal arrays share a bucket.
			a := v.arrayVal()
			b.WriteByte('a')
			b.WriteString(strconv.Itoa(len(a.Dims)))
			for _, d := range a.Dims {
				b.WriteByte(':')
				b.WriteString(strconv.Itoa(d))
			}
			for _, lb := range a.Lbounds {
				b.WriteByte(';')
				b.WriteString(strconv.FormatInt(int64(lb), 10))
			}
			b.WriteByte('=')
			writeRowKey(b, a.Elements)
		case ValRange:
			// A range keys structurally over its CANONICAL form (PG range btree — spec/design/ranges.md
			// §6), under a distinct 'r' tag: the empty flag, then each bound's presence (infinite = '_'),
			// inclusivity, and the bound value's own key recursively. Because the stored form is canonical,
			// two equal ranges produce the identical key (rangeTotalCmp == 0 ⇔ same key), so they share a
			// DISTINCT/GROUP BY bucket. NULL ranges key as 'n' (the whole-value NULL above).
			rv := v.rangeVal()
			b.WriteByte('r')
			if rv.Empty {
				b.WriteByte('e')
				break
			}
			b.WriteByte('n') // non-empty marker
			writeRangeBoundKey(b, rv.Lower, rv.LowerInc)
			writeRangeBoundKey(b, rv.Upper, rv.UpperInc)
		case ValJSON:
			// json keys on its verbatim text under a distinct 'J' tag (the value-level equality,
			// consistent with the structural derive). Length-prefixed (arbitrary UTF-8 content).
			// Never reached through SQL in J0 (json is non-comparable — 42883).
			b.WriteByte('J')
			b.WriteString(strconv.Itoa(len(v.str())))
			b.WriteByte(':')
			b.writeBody(v.str())
		case ValJSONB:
			// jsonb keys STRUCTURALLY under a distinct 'B' tag (json.go writeJsonbDistinctKey): the
			// walk emits each number's value-canonical decimal string, so Cmp-equal documents share
			// one DISTINCT/GROUP BY bucket (`{"a":1}` and `{"a":1.0}` are equal — json.md §5; the
			// canonical text render keeps the scale and would split them).
			b.WriteByte('B')
			writeJsonbDistinctKey(&b.b, v.jsonb())
		case ValEnum:
			// An enum keys by its label's sort key (spec/design/enum.md §3), under a distinct 'E' tag;
			// only values of one enum type ever share a column.
			key := v.enumLabel().SortKey
			b.WriteByte('E')
			b.WriteString(strconv.Itoa(len(key)))
			b.WriteByte(':')
			b.writeBody(string(key))
		case valUnfetched:
			// A key is always built from resolved values (large-values.md §16).
			panic("BUG: an unfetched value reached a dedup or grouping key")
		}
	}
}

// writeRangeBoundKey appends one canonical range bound to a distinctRowKey buffer: '_' for an
// infinite (nil) bound, else the inclusivity flag ('[' / '(') and the bound value's own recursive key.
func writeRangeBoundKey(b *rowKeyBuilder, bound *Value, inc bool) {
	if bound == nil {
		b.WriteByte('_')
		return
	}
	if inc {
		b.WriteByte('[')
	} else {
		b.WriteByte('(')
	}
	writeRowKey(b, []Value{*bound})
}

// floatCanonicalKey is a collision-free string of a float's total-order equivalence class
// (spec/design/float.md §3): every NaN → "nan", -0 → +0, otherwise the native shortest round
// trip, which is never displayed and only has to be distinct per value. So -0/+0 and any two NaNs
// key identically (they dedup to one DISTINCT/GROUP BY bucket).
func floatCanonicalKey(f float64) string {
	if math.IsNaN(f) {
		return "nan"
	}
	return strconv.FormatFloat(canonicalizeFloat64(f), 'g', -1, 64)
}
