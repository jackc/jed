package jed

import (
	"cmp"
	"maps"
	"slices"
)

// A whole sample gives us positions in a full integer PK scan even for
// sparse keys if all of them fit in the MCV list (estimator.md §8.3).
func (db *engine) wholeIntegerStatistics(rel scopeRel, column int) *columnStatistics {
	if !rel.table.Columns[column].Type.IsInteger() {
		return nil
	}
	pop, fact := db.currentColumnPopulation(rel, column)
	if fact == nil || fact.Stale || int64(fact.SampleRows) != fact.AnalyzedRows || pop.rows != fact.AnalyzedRows {
		return nil
	}
	return fact
}

// Return the ascending one-based rank, or zero for a key outside the domain.
func existenceRanks(fact *columnStatistics, rows int64) func(int64) int64 {
	if fact == nil || rows != fact.AnalyzedRows || rows == 0 {
		return nil
	}
	if int64(len(fact.MCV)) == rows {
		// Every frequency is one on a PK, so MCV ties are already in key order.
		return func(key int64) int64 {
			pos, found := slices.BinarySearchFunc(fact.MCV, key, func(m statisticsMCV, k int64) int {
				return cmp.Compare(m.Value.Value.num, k)
			})
			if !found {
				return 0
			}
			return int64(pos + 1)
		}
	}
	hist := fact.Histogram
	if len(hist) < 2 {
		return nil
	}
	lo, hi := hist[0].Value.num, hist[len(hist)-1].Value.num
	if hi < lo || uint64(hi)-uint64(lo) != uint64(rows-1) {
		return nil
	}
	return func(key int64) int64 {
		if key < lo || key > hi {
			return 0
		}
		return key - lo + 1
	}
}

func (db *engine) existenceKeyList(j *existenceJoin, body *selectPlan, driver scopeRel) ([]statisticsMCV, bool) {
	fact := db.wholeIntegerStatistics(driver, j.inner[0])
	if fact == nil || j.anti && !j.indexOnly() {
		return nil, false
	}
	var covered int64
	smallest := fact.AnalyzedRows
	for _, m := range fact.MCV {
		covered += int64(m.Frequency)
		smallest = min(smallest, int64(m.Frequency))
	}
	if covered != int64(fact.SampleNonNullRows) {
		return nil, false
	}
	if covered > 0 && !j.indexOnly() {
		// Even the least common key must have more than a single
		// rounded-up survivor to predict a match after local filtering.
		_, hits, _ := db.estimateExistenceTargets(j, body, driver, smallest)
		if estimateSelectivity(db.estimatePredicateSelectivityWithStatistics(body, j.local), hits) <= 1 {
			return nil, false
		}
	}
	return fact.MCV, true
}

type orderedExistenceEstimate struct {
	read   int64
	filter planEstimate
}

type orderedExistenceProbe struct {
	join                 *existenceJoin
	height, hits, misses int64
}

// Estimate the selected indexed joins only. No key list is a predicate
// proof, and none participates in choosing or executing an access path.
func (db *engine) estimateOrderedExistence(sp *selectPlan, rows, target int64) *orderedExistenceEstimate {
	joins := sp.phys.existence
	if len(joins) == 0 || len(joins) > 64 || !sp.phys.pkOrdered || sp.phys.relBounds[0] != nil ||
		sp.distinctOn != 0 || len(sp.groupKeys) != 0 || !streamingScanEligible(sp) {
		return nil
	}
	outer, ok := db.planRelScope(sp.rels[0])
	if !ok || len(outer.table.PK) != 1 {
		return nil
	}
	pk := outer.table.PK[0]
	rank := existenceRanks(db.wholeIntegerStatistics(outer, pk), rows)
	if rank == nil {
		return nil
	}
	terms := flattenConjuncts(sp.filter)
	if len(terms) != len(joins) {
		return nil
	}
	probes := make([]orderedExistenceProbe, len(joins))
	// Each bit represents one predicate in evaluation order. A surviving
	// rank has exactly the positive predicates set; unlisted ranks have none.
	var positive uint64
	listed := make(map[int64]uint64)
	for i, term := range terms {
		if term.kind == reNot {
			term = term.operand
		}
		j := joins[i]
		if term.existence != j || j.index == nil || j.outer[0] != pk {
			return nil
		}
		body := term.subPlan.sel
		driver, ok := db.planRelScope(body.rels[0])
		if !ok {
			return nil
		}
		keys, ok := db.existenceKeyList(j, body, driver)
		if !ok {
			return nil
		}
		index := db.relationSnap(driver.db, driver.table.Name).indexStore(j.index.nameKey)
		probes[i] = orderedExistenceProbe{join: j, height: int64(index.Height())}
		if !j.anti {
			positive |= 1 << i
		}
		for _, key := range keys {
			r := rank(key.Value.Value.num)
			if r == 0 {
				continue
			}
			if sp.phys.pkReverse {
				r = rows - r + 1
			}
			listed[r] |= 1 << i
		}
	}

	if *sp.limit == 0 {
		target = 0
	}
	return estimateExistencePrefix(rows, target, listed, positive, probes)
}

func estimateExistencePrefix(rows, target int64, listed map[int64]uint64, positive uint64, probes []orderedExistenceProbe) *orderedExistenceEstimate {
	var est orderedExistenceEstimate
	// Visit listed ranks individually and unlisted gaps as a single run.
	// After LIMIT only the unbounded logical count needs to advance.
	visit := func(mask uint64, count int64) {
		if mask == positive {
			est.filter.logicalRows += count
		}
		if count == 0 || est.filter.rows == target {
			return
		}
		if mask == positive {
			count = min(count, target-est.filter.rows)
			est.filter.rows += count
		}
		est.read += count
		for i := range probes {
			hit := mask&(1<<i) != 0
			if hit {
				probes[i].hits += count
			} else {
				probes[i].misses += count
			}
			if hit == probes[i].join.anti {
				break
			}
		}
	}
	var prev int64
	for _, r := range slices.Sorted(maps.Keys(listed)) {
		visit(0, r-prev-1)
		visit(listed[r], 1)
		prev = r
	}
	visit(0, rows-prev)
	// Retain one AND evaluation per connector per input. Short-circuiting
	// skips both the EXISTS probe and its optional NOT expression.
	addPlanUnit(&est.filter, estimatorUnitOperatorEval, satEstimateMul(int64(len(probes)-1), est.read))
	for _, probe := range probes {
		operators := int64(1)
		if probe.join.anti {
			operators++
		}
		addPlanUnit(&est.filter, estimatorUnitOperatorEval, satEstimateMul(operators, probe.hits+probe.misses))
		addPlanEstimateUnits(&est.filter, probe.join.estimate(probe.hits))
		addPlanUnit(&est.filter, estimatorUnitPageRead, satEstimateMul(probe.height, probe.misses))
	}
	return &est
}
