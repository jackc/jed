package jed

// P9 deterministic column statistics collection and snapshot state.

import (
	"bytes"
	"container/heap"
	"math"
	"math/big"
	"math/bits"
	"slices"
	"sort"
	"strings"
)

type statisticsValue struct {
	Value Value
	Key   []byte
}

type statisticsMCV struct {
	Value     statisticsValue
	Frequency uint32
}

type columnStatistics struct {
	AnalyzedRows      int64
	Stale             bool
	NullCount         int64
	WidthSum          int64
	DistinctCount     *int64
	SampleRows        uint32
	SampleNonNullRows uint32
	MCV               []statisticsMCV
	Histogram         []statisticsValue
	// Terms holds the GIN term facts, present exactly for a term-eligible column
	// (statistics.md §4.5).
	Terms *termStatistics
}

// termStatistics is a term-eligible column's GIN term facts (statistics.md §4.5): the saturated
// count of term occurrences, the row-count estimate for an unlisted term (0 = the list is
// complete), and the most common terms with their row counts, in descending count then ascending
// byte order.
type termStatistics struct {
	Occurrences   int64
	UntrackedRows int64
	Entries       []termStatisticsEntry
}

type termStatisticsEntry struct {
	Term []byte
	Rows int64
}

// termEligible reports whether this resolved column type has a GIN operator class (statistics.md
// §4.5): jsonb, or an array whose element type a GIN index admits.
func termEligible(ct colType) bool {
	if ct.Host != nil {
		return ct.Host == jsonbHostType // jsonb_ops (gin.md §2.1), the entry's opclass
	}
	return ct.Elem != nil && ginElementAdmitted(*ct.Elem)
}

// termCounter is PostgreSQL's lossy counting over GIN term occurrences (statistics.md §4.5), bucket
// width statisticsTermBucketWidth. Removal is a per-entry predicate, so the map's iteration order
// never reaches the result.
type termCounter struct {
	occurrences int64
	entries     map[string]*termCount
	pruned      bool
	oversized   bool
}

type termCount struct {
	count, delta int64
}

func (c *termCounter) add(term []byte) {
	if c.occurrences < math.MaxInt64 {
		c.occurrences++
	}
	bucket := c.occurrences/statisticsTermBucketWidth + boolInt64(c.occurrences%statisticsTermBucketWidth != 0)
	if len(term) > statisticsMaxValueBytes {
		c.oversized = true
	} else if entry, ok := c.entries[string(term)]; ok {
		entry.count++
	} else {
		if c.entries == nil {
			c.entries = make(map[string]*termCount)
		}
		c.entries[string(term)] = &termCount{count: 1, delta: bucket - 1}
	}
	if c.occurrences%statisticsTermBucketWidth == 0 {
		for term, entry := range c.entries {
			if entry.count+entry.delta <= bucket {
				delete(c.entries, term)
				c.pruned = true
			}
		}
	}
}

func (c *termCounter) finish() *termStatistics {
	ranked := make([]termStatisticsEntry, 0, len(c.entries))
	for term, entry := range c.entries {
		ranked = append(ranked, termStatisticsEntry{Term: []byte(term), Rows: entry.count})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].Rows != ranked[j].Rows {
			return ranked[i].Rows > ranked[j].Rows
		}
		return bytes.Compare(ranked[i].Term, ranked[j].Term) < 0
	})
	untracked := int64(0)
	if len(ranked) > statisticsTermEntries {
		untracked = max64(untracked, ranked[statisticsTermEntries].Rows)
	}
	if c.pruned {
		untracked = max64(untracked, c.occurrences/statisticsTermBucketWidth+
			boolInt64(c.occurrences%statisticsTermBucketWidth != 0))
	}
	if c.oversized {
		untracked = max64(untracked, 1)
	}
	if len(ranked) > statisticsTermEntries {
		ranked = ranked[:statisticsTermEntries]
	}
	return &termStatistics{Occurrences: c.occurrences, UntrackedRows: untracked, Entries: ranked}
}

func boolInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

// Joins can use the scaled domain without materializing the MCV list for every candidate.
type columnPopulation struct {
	rows, nullRows, nonnullRows int64
	ndv                         *int64
	averageWidth                *int64
}

type currentColumnStatistics struct {
	columnPopulation
	mcv      []currentStatisticsMCV
	residual int64 // Non-NULL rows left after scaling and capping all MCVs.
	// histogram shares the snapshot's immutable fact, like the MCV keys.
	histogram []statisticsValue
	// interpolates reports whether the column type interpolates within a bucket (statistics.md §6.2).
	interpolates bool
	completeMCV  bool
}

// statisticsProbe is a plan-time comparison operand converted to the column's type: its statistics
// key and the typed value §6.2's within-bucket interpolation measures. beyond is +1 for an integer
// above the column type's range, -1 for one below it, and 0 otherwise (§6).
type statisticsProbe struct {
	key    []byte
	value  Value
	beyond int
}

// statisticsInterpolates reports whether a column type has the numeric distance statistics.md §6.2
// interpolates over.
func statisticsInterpolates(ty dataType) bool {
	if ty.hostPath() {
		// A host type of a numeric class (an integer class, decimal) interpolates as the built-in of
		// its class (host-types.md §8).
		return layoutClasses[hostClassOfCode[ty.Host.ClassCode]].numeric
	}
	scalar, ok := ty.AsScalar()
	if !ok {
		return false
	}
	// A numeric layout class: the integer classes and decimal (layout-classes.md §3).
	return scalar.classNumeric()
}

// statisticsBucketOffset is floor(S × (v - lo) / (hi - lo)) for lo < v < hi (statistics.md §6.2),
// or false when the values are not one interpolating family.
func statisticsBucketOffset(lo, v, hi Value) (int64, bool) {
	scale := int64(statisticsInterpolationScale)
	// A decimal-class host value measures as a decimal (host-types.md §8).
	lo, v, hi = carrierOf(lo), carrierOf(v), carrierOf(hi)
	if lo.kind == ValDecimal && v.kind == ValDecimal && hi.kind == ValDecimal {
		low := *lo.decimal()
		offset := v.decimal().sub(low)
		width := hi.decimal().sub(low)
		if width.IsZero() || width.neg || offset.neg {
			return 0, false
		}
		// The exact floor: subtract the remainder, then the division has an integer quotient.
		scaled := decimalFromInt64(scale).mulExact(offset)
		remainder, err := scaled.rem(width)
		if err != nil {
			return 0, false
		}
		quotient, err := scaled.sub(remainder).div(width)
		if err != nil {
			return 0, false
		}
		q, ok := quotient.toInt64Round()
		if !ok {
			return 0, false
		}
		return min(max(q, 0), scale), true
	}
	position := func(value Value) bool {
		switch value.kind {
		case ValInt, ValDate, ValTime, ValTimestamp, ValTimestamptz:
			return true
		case ValHost:
			return value.hostIsInt() // an integer-class host value: num is its lane value
		}
		return false
	}
	if !position(lo) || !position(v) || !position(hi) {
		return 0, false
	}
	if hi.num <= lo.num || v.num < lo.num || v.num >= hi.num {
		return 0, false
	}
	// lo <= v < hi, so both differences fit a uint64 and the 128-bit product's quotient is below S.
	offset := uint64(v.num) - uint64(lo.num)
	width := uint64(hi.num) - uint64(lo.num)
	high, low := bits.Mul64(offset, uint64(scale))
	q, _ := bits.Div64(high, low, width)
	return int64(q), true
}

// statisticsHistogramCDF is the probe's histogram position in units of 1/((bound_count - 1) × S)
// (statistics.md §6.2): the step ordinal for a type without a numeric distance, interpolated within
// the bucket otherwise.
func statisticsHistogramCDF(current *currentColumnStatistics, probe statisticsProbe, inclusive bool) int64 {
	scale := int64(statisticsInterpolationScale)
	bounds := len(current.histogram)
	below := sort.Search(bounds, func(i int) bool { return bytes.Compare(current.histogram[i].Key, probe.key) >= 0 })
	through := sort.Search(bounds, func(i int) bool { return bytes.Compare(current.histogram[i].Key, probe.key) > 0 })
	if !current.interpolates {
		if inclusive {
			return int64(through) * scale
		}
		return int64(below) * scale
	}
	if below < through {
		if inclusive {
			return int64(through-1) * scale
		}
		return int64(below) * scale
	}
	if below == 0 {
		return 0
	}
	if below == bounds {
		return int64(bounds-1) * scale
	}
	offset, ok := statisticsBucketOffset(current.histogram[below-1].Value, probe.value, current.histogram[below].Value)
	if !ok {
		offset = scale
	}
	return int64(below-1)*scale + offset
}

// statisticsHistogramRows is the histogram's share of residual across span histogram-position units
// (statistics.md §6).
func statisticsHistogramRows(current *currentColumnStatistics, residual, span int64) int64 {
	rows := statisticsScale(residual, max(span, 0), int64(len(current.histogram)-1)*statisticsInterpolationScale)
	return min(rows, residual)
}

type currentStatisticsMCV struct {
	key  []byte
	rows int64
}

func statisticsSelectivity(rows, population int64) selectivityExpr {
	if rows <= 0 || population <= 0 {
		return selectivityExpr{kind: selectivityZero}
	}
	if rows >= population {
		return selectivityExpr{kind: selectivityAll}
	}
	return fractionSelectivity(estimatorFraction{numerator: rows, denominator: population})
}

func statisticsScale(n, numerator, denominator int64) int64 {
	if n <= 0 || numerator <= 0 || denominator <= 0 {
		return 0
	}
	if n == denominator {
		return numerator
	}
	return scaleEstimateCeil(n, estimatorFraction{numerator: numerator, denominator: denominator})
}

func (db *engine) columnFacts(rel scopeRel, column int) (*columnStatistics, int64) {
	fact := db.columnStatisticsScoped(rel.db, rel.table.Name, column)
	if fact == nil {
		return nil, 0
	}
	rows, known := db.lkpStoreScoped(rel.db, rel.table.Name).Count()
	if !known {
		rows = 0
	}
	if fact.AnalyzedRows == 0 && rows != 0 {
		return nil, 0
	}
	return fact, rows
}

func (db *engine) currentColumnPopulation(rel scopeRel, column int) (columnPopulation, *columnStatistics) {
	fact, rows := db.columnFacts(rel, column)
	if fact == nil {
		return columnPopulation{}, nil
	}
	return scaleColumnPopulation(fact, rows), fact
}

func scaleColumnPopulation(fact *columnStatistics, rows int64) columnPopulation {
	nullRows := int64(0)
	if fact.AnalyzedRows != 0 {
		nullRows = statisticsScale(rows, fact.NullCount, fact.AnalyzedRows)
		if nullRows > rows {
			nullRows = rows
		}
	}
	nonnullRows := rows - nullRows
	analyzedNonnull := fact.AnalyzedRows - fact.NullCount
	var ndv *int64
	if fact.DistinctCount != nil {
		current := int64(0)
		distinct := *fact.DistinctCount
		if analyzedNonnull != 0 {
			lh, ll := bits.Mul64(uint64(distinct), statisticsNDVScaleDenominator)
			rh, rl := bits.Mul64(uint64(analyzedNonnull), statisticsNDVScaleNumerator)
			if lh > rh || (lh == rh && ll > rl) {
				current = statisticsScale(nonnullRows, distinct, analyzedNonnull)
			} else {
				current = distinct
			}
			if current > nonnullRows {
				current = nonnullRows
			}
		}
		ndv = &current
	}
	var averageWidth *int64
	if analyzedNonnull > 0 {
		width := fact.WidthSum / analyzedNonnull
		if fact.WidthSum%analyzedNonnull != 0 {
			width++
		}
		averageWidth = &width
	}
	return columnPopulation{rows: rows, nullRows: nullRows, nonnullRows: nonnullRows, ndv: ndv, averageWidth: averageWidth}
}

// Reuse scaled facts, never a comparison result. A column's immutable
// ANALYZE record and current population identify the scale calculation.
type scaledColumn struct {
	fact    *columnStatistics
	current *currentColumnStatistics
}

func (db *engine) currentColumnStatistics(rel scopeRel, column int) *currentColumnStatistics {
	fact, rows := db.columnFacts(rel, column)
	if fact == nil {
		return nil
	}
	interpolates := statisticsInterpolates(rel.table.Columns[column].Type)
	frame := db.currentPlanFrame()
	if frame != nil {
		for _, cached := range frame.statistics {
			if cached.fact == fact && cached.current.rows == rows && cached.current.interpolates == interpolates {
				return cached.current
			}
		}
	}
	population := scaleColumnPopulation(fact, rows)
	remaining := population.nonnullRows
	mcv := make([]currentStatisticsMCV, 0, len(fact.MCV))
	var sampledMCVRows uint64
	for _, entry := range fact.MCV {
		scaled := statisticsScale(population.rows, int64(entry.Frequency), int64(fact.SampleRows))
		if scaled > remaining {
			scaled = remaining
		}
		remaining -= scaled
		// The keys share the snapshot's immutable fact: planning reads them on every estimate, so a
		// copy per call dominated the planning of a statement over analyzed columns.
		mcv = append(mcv, currentStatisticsMCV{key: entry.Value.Key, rows: scaled})
		sampledMCVRows += uint64(entry.Frequency)
	}
	current := &currentColumnStatistics{
		columnPopulation: population,
		residual:         remaining, mcv: mcv, histogram: fact.Histogram,
		interpolates: interpolates,
		completeMCV: !fact.Stale && int64(fact.SampleRows) == fact.AnalyzedRows &&
			sampledMCVRows == uint64(fact.SampleNonNullRows),
	}
	if frame != nil && len(frame.statistics) < 16 {
		frame.statistics = append(frame.statistics, scaledColumn{fact, current})
	}
	return current
}

// ginTermEstimate is a GIN-served predicate's estimate from term statistics (statistics.md §6.1):
// the rows it admits, the posting-list entries a GIN gather reads, and the estimated total entries
// in the index.
type ginTermEstimate struct {
	rows, entries, totalEntries int64
}

// statisticsGinEstimate prices a GIN predicate over the local column with a literal operand from the
// column's term facts (statistics.md §6.1). nil — the structural default applies — when the column
// has no term facts, the operand is not a plan-time literal, or the query falls back to a full scan.
func (db *engine) statisticsGinEstimate(rel scopeRel, column int, opclass ginOpclass, strategy ginStrategy, operand *rExpr) *ginTermEstimate {
	fact := db.columnStatisticsScoped(rel.db, rel.table.Name, column)
	if fact == nil || fact.Terms == nil {
		return nil
	}
	termFacts := fact.Terms
	value, ok := statisticsGinOperandValue(operand, rel.table.Columns[column].Type, strategy, termFacts)
	if !ok {
		return nil
	}
	current := db.currentColumnStatistics(rel, column)
	if current == nil {
		return nil
	}
	n := current.rows
	totalEntries := statisticsScale(n, termFacts.Occurrences, fact.AnalyzedRows)
	store := db.lkpStoreScoped(rel.db, rel.table.Name)
	if store == nil {
		return nil
	}
	query, err := ginQueryTerms(opclass, store.columnType(column), strategy, value)
	if err != nil {
		return nil
	}
	switch query.kind {
	case ginQueryEmpty:
		return &ginTermEstimate{totalEntries: totalEntries}
	case ginQueryFullScan, ginQueryWithEmpty:
		// The empty item has no term statistics (an empty array has no term): no estimate
		// (statistics.md §6.1).
		return nil
	}
	termRows := func(term []byte) int64 {
		if current.nonnullRows == 0 {
			return 0
		}
		for _, entry := range termFacts.Entries {
			if bytes.Equal(entry.Term, term) {
				return min64(statisticsScale(n, entry.Rows, fact.AnalyzedRows), current.nonnullRows)
			}
		}
		if termFacts.UntrackedRows == 0 && !fact.Stale {
			return 0
		}
		half := termFacts.UntrackedRows/2 + termFacts.UntrackedRows%2
		return max64(min64(statisticsScale(n, half, fact.AnalyzedRows), current.nonnullRows), 1)
	}
	tree := query.tree
	if tree == nil {
		tree = ginTreeFromTerms(strategy.isAny(), query.terms)
	}
	rows, entries := ginTreeEstimate(tree, termRows, n, current.nonnullRows)
	return &ginTermEstimate{rows: rows, entries: entries, totalEntries: totalEntries}
}

// ginTreeEstimate is a GIN query tree's (rows, gin_entry) estimate (statistics.md §6.1), following
// the gather's evaluation (gin.md §2.2/§6): a term reads its rows. An Or sums its leaves and children
// (rows capped at the non-NULL rows). An And folds its leaves rarest-first under independence — the
// first read whole, each later term probed at the survivors — then each child in order, whose entries
// add whole and whose rows scale the survivors.
func ginTreeEstimate(t *ginTree, termRows func([]byte) int64, n, nonnull int64) (int64, int64) {
	switch t.kind {
	case ginTreeTerm:
		r := termRows(t.term)
		return r, r
	case ginTreeOr:
		var sum, entries int64
		for _, term := range t.leaves {
			r := termRows(term)
			sum = satEstimateAdd(sum, r)
			entries = satEstimateAdd(entries, r)
		}
		for _, child := range t.rest {
			r, e := ginTreeEstimate(child, termRows, n, nonnull)
			sum = satEstimateAdd(sum, r)
			entries = satEstimateAdd(entries, e)
		}
		return min64(sum, nonnull), entries
	}
	type pricedTerm struct {
		rows int64
		term []byte
	}
	priced := make([]pricedTerm, len(t.leaves))
	for i, term := range t.leaves {
		priced[i] = pricedTerm{rows: termRows(term), term: term}
	}
	sort.Slice(priced, func(i, j int) bool {
		if priced[i].rows != priced[j].rows {
			return priced[i].rows < priced[j].rows
		}
		return bytes.Compare(priced[i].term, priced[j].term) < 0
	})
	rest := t.rest
	var rows, entries int64
	if len(priced) > 0 {
		rows, entries = priced[0].rows, priced[0].rows
		for _, p := range priced[1:] {
			entries = satEstimateAdd(entries, rows)
			rows = statisticsScale(rows, p.rows, n)
		}
	} else if len(rest) > 0 {
		rows, entries = ginTreeEstimate(rest[0], termRows, n, nonnull)
		rest = rest[1:]
	}
	for _, child := range rest {
		r, e := ginTreeEstimate(child, termRows, n, nonnull)
		entries = satEstimateAdd(entries, e)
		rows = statisticsScale(rows, r, n)
	}
	return rows, entries
}

// statisticsGinTotalEntries is a term-eligible column's estimated total GIN term occurrences at its
// current row count (statistics.md §6.1), or ok=false without term facts.
func (db *engine) statisticsGinTotalEntries(rel scopeRel, column int) (int64, bool) {
	fact := db.columnStatisticsScoped(rel.db, rel.table.Name, column)
	if fact == nil || fact.Terms == nil {
		return 0, false
	}
	current := db.currentColumnStatistics(rel, column)
	if current == nil {
		return 0, false
	}
	return statisticsScale(current.rows, fact.Terms.Occurrences, fact.AnalyzedRows), true
}

// A plain built-in cast on a binding. Callers must check the bound value.
func plainParameterCast(expr *rExpr) bool {
	return expr.kind == reCast && expr.operand.kind == reParam && expr.typmod == nil &&
		expr.varchar == nil && expr.temporal == nil && expr.kreg == nil && expr.castElem == nil
}

// statisticsGinConstant reads a term without running a cast. Reading the parameter
// through its frame also marks the probe sensitive before we can test the fit.
func statisticsGinConstant(expr *rExpr) (Value, bool) {
	if plainParameterCast(expr) {
		param := expr.operand
		v, ok := param.plan.boundValue(param.index)
		return v, ok && ginValueFits(colType{Scalar: expr.result}, v)
	}
	c := estimatorValue(expr)
	if c == nil {
		return Value{}, false
	}
	if c.kind == reConstArray {
		return arrayValueOf(c.cArray), true
	}
	value, err := rExprConstToValue(c)
	return value, err == nil
}

// statisticsGinOperandValue reads a scalar, folded array or one-dimensional
// ARRAY[...] whose elements are all known (statistics.md §6.1).
func statisticsGinOperandValue(operand *rExpr, col dataType, strategy ginStrategy, facts *termStatistics) (Value, bool) {
	if operand.kind != reArray || operand.nested {
		return statisticsGinConstant(operand)
	}
	// One integer term determines both rows and posting work. A second
	// term would also make key identity matter for deduplication.
	if len(operand.sargs) == 1 && (strategy == ginContains || strategy == ginOverlaps) && col.Array != nil && col.Array.IsInteger() {
		elem := operand.sargs[0]
		typ := col.Array.Scalar
		if plainParameterCast(elem) && elem.result == typ {
			elem = elem.operand
		}
		if v, ok := frequencyParam(elem, typ, len(facts.Entries), func(i int) ([]byte, int64) {
			e := facts.Entries[i]
			return e.Term, e.Rows
		}); ok {
			return ArrayValue([]Value{v}), true
		}
	}
	values := make([]Value, len(operand.sargs))
	for i, elem := range operand.sargs {
		v, ok := statisticsGinConstant(elem)
		if !ok {
			return Value{}, false
		}
		values[i] = v
	}
	return ArrayValue(values), true
}

// statisticsGinLeafSelectivity is the logical selectivity of a GIN-served leaf from term statistics
// (statistics.md §6.1). Array = keeps its structural equality estimate as a logical leaf.
func (db *engine) statisticsGinLeafSelectivity(expr *rExpr, rel scopeRel) (selectivityExpr, bool) {
	switch expr.kind {
	case reArrayFunc, reQuantified, reJsonContains, reJsonHasKey, reJsonPathFn:
	default:
		return selectivityExpr{}, false
	}
	for column, declared := range rel.table.Columns {
		// A column without term facts (not term-eligible when analyzed) prices nothing below.
		opclass, ok := ginOpclassFor(declared.Type)
		if !ok {
			continue
		}
		strategy, operand, ok := ginMatch(expr, rel.offset+column, opclass)
		if !ok {
			continue
		}
		if strategy == ginEqual {
			return selectivityExpr{}, false
		}
		current, fact := db.currentColumnPopulation(rel, column)
		if fact == nil || fact.Terms == nil {
			return selectivityExpr{}, false
		}
		// Containing an empty array tests only whether the column is
		// non-NULL. This is a logical estimate, not a posting count.
		if strategy == ginContains && !opclass.jsonb && opclass.host == nil && ginEmptyArrayOperand(operand) {
			return statisticsSelectivity(current.nonnullRows, current.rows), true
		}
		estimate := db.statisticsGinEstimate(rel, column, opclass, strategy, operand)
		if estimate == nil {
			return selectivityExpr{}, false
		}
		return statisticsSelectivity(estimate.rows, current.rows), true
	}
	return selectivityExpr{}, false
}

func statisticsColumn(expr *rExpr, rel scopeRel) (int, bool) {
	if expr == nil || expr.kind != reColumn || expr.index < rel.offset ||
		expr.index >= rel.offset+len(rel.table.Columns) {
		return 0, false
	}
	return expr.index - rel.offset, true
}

func statisticsComparison(expr *rExpr, rel scopeRel) (int, binaryOp, *rExpr, bool) {
	if expr == nil || expr.kind != reCompare {
		return 0, 0, nil, false
	}
	if column, ok := statisticsColumn(expr.lhs, rel); ok {
		if _, err := rExprConstToValue(expr.rhs); err == nil || expr.rhs.kind == reParam {
			return column, expr.op, expr.rhs, true
		}
	}
	if column, ok := statisticsColumn(expr.rhs, rel); ok {
		if _, err := rExprConstToValue(expr.lhs); err == nil || expr.lhs.kind == reParam {
			return column, flipCompare(expr.op), expr.lhs, true
		}
	}
	return 0, 0, nil, false
}

func (db *engine) statisticsValueProbe(value Value, rel scopeRel, column int) (statisticsProbe, bool) {
	declared := rel.table.Columns[column]
	value, ok := statisticsKeyValue(value, declared.Type)
	if !ok {
		return statisticsProbe{}, false
	}
	if value.kind == ValInt && declared.Type.IsInteger() && !declared.Type.Scalar.InRange(value.num) {
		// The key encoder keeps only the type's low bytes. These keys sort before and after every
		// stored one instead.
		if value.num < 0 {
			return statisticsProbe{key: []byte{}, value: value, beyond: -1}, true
		}
		key := bytes.Repeat([]byte{0xff}, declared.Type.Scalar.WidthBytes()+1)
		return statisticsProbe{key: key, value: value, beyond: 1}, true
	}
	var coll *compiledCollation
	if declared.Collation != "" {
		coll = db.relationSnap(rel.db, rel.table.Name).resolveCollation(declared.Collation)
	}
	key, err := encodeTypedKey(declared.Type, value, coll)
	return statisticsProbe{key: key, value: value}, err == nil
}

func (db *engine) statisticsLiteralProbe(literal *rExpr, rel scopeRel, column int) (statisticsProbe, bool) {
	c := estimatorValue(literal)
	if c == nil {
		return statisticsProbe{}, false
	}
	value, err := rExprConstToValue(c)
	if err != nil {
		return statisticsProbe{}, false
	}
	return db.statisticsValueProbe(value, rel, column)
}

// statisticsLiteralRows is the rows a column comparison with a non-NULL plan-time literal admits
// (statistics.md §6). A parameter whose value is unavailable takes the generic equality estimate,
// never an MCV or histogram bucket (estimator.md §6.1).
func (db *engine) statisticsLiteralRows(current *currentColumnStatistics, op binaryOp, literal *rExpr, rel scopeRel, column int) (int64, bool) {
	param := literal.kind == reParam
	if param {
		if rows, ok := db.statisticsParamRows(current, op, literal, rel, column); ok {
			return rows, true
		}
	}
	if probe, ok := db.statisticsLiteralProbe(literal, rel, column); ok {
		return statisticsComparisonRows(current, op, probe), true
	}
	if !param || op != opEq && op != opNe || current.ndv == nil {
		return 0, false
	}
	equality := statisticsScale(current.nonnullRows, 1, max64(1, *current.ndv))
	if op == opNe {
		equality = current.nonnullRows - equality
	}
	return equality, true
}

// Both logical selectivity and access pricing see the same equality
// frequency. A range read must still go through the exact value path.
func (db *engine) statisticsParamRows(current *currentColumnStatistics, op binaryOp, param *rExpr, rel scopeRel, column int) (int64, bool) {
	if rows, ok := statisticsValueBlindRows(current, op, rel, column); ok {
		return rows, true
	}
	col := rel.table.Columns[column]
	if (op != opEq && op != opNe) || !col.Type.IsInteger() || col.Collation != "" {
		return 0, false
	}
	v, ok := frequencyParam(param, col.Type.Scalar, len(current.mcv), func(i int) ([]byte, int64) {
		e := current.mcv[i]
		return e.key, e.rows
	})
	if !ok {
		return 0, false
	}
	probe, ok := db.statisticsValueProbe(v, rel, column)
	if !ok {
		return 0, false
	}
	return statisticsComparisonRows(current, op, probe), true
}

// statisticsValueBlindRows is an equality (or <>) estimate no non-NULL value can change
// (estimator.md §6.1): the facts hold no MCV and do not prove absence, so every value in the
// column type's range falls in the residual population and takes the NDV average — exactly the
// literal estimate, read without the value. A parameter of a wider integer type is assumed to fit.
// This keeps a key lookup on an analyzed table parameter-insensitive. A collated text column is
// excluded because its sort key can fail for a value, which the literal path turns into the
// structural fallback.
func statisticsValueBlindRows(current *currentColumnStatistics, op binaryOp, rel scopeRel, column int) (int64, bool) {
	if op != opEq && op != opNe || len(current.mcv) != 0 || current.completeMCV ||
		rel.table.Columns[column].Collation != "" || current.ndv == nil {
		return 0, false
	}
	equality := statisticsScale(current.nonnullRows, 1, max64(1, *current.ndv))
	if op == opNe {
		equality = current.nonnullRows - equality
	}
	return equality, true
}

// statisticsKeyValue adapts a comparison literal to the column's stored-key family. Resolved
// integer/decimal comparisons promote the integer, although the RExpr retains a ValInt constant.
// Other mismatched families use the deterministic row-count fallback instead of entering a key
// encoder whose value/type agreement is an internal invariant.
func statisticsKeyValue(value Value, ty dataType) (Value, bool) {
	if value.kind == ValNull {
		return Value{}, false
	}
	if ty.Range != nil {
		return value, value.kind == ValRange
	}
	// An enum literal probe is the literal's enum value (statistics.md §4.1).
	if ty.Enum != nil {
		return value, value.kind == ValEnum
	}
	if ty.hostPath() {
		// A host value, or an inline built-in's of its own kind (json's, jsonb's).
		return value, value.kind == ValHost || (ty.Host.entry != nil && ty.Host.entry.valueKind != 0 && value.kind == ty.Host.entry.valueKind)
	}
	if ty.Comp != nil || ty.Array != nil || ty.Record != nil {
		return Value{}, false
	}
	if ty.Scalar == scalarDecimal && value.kind == ValInt {
		return DecimalValue(decimalFromInt64(value.num)), true
	}
	if ty.Scalar.IsFloat() && (value.kind == ValFloat32 || value.kind == ValFloat64) {
		// A float of the other width (a per-pair float comparison): exactly converted, or none.
		return pointValue(ty.Scalar, value)
	}
	ok := (ty.Scalar.IsInteger() && value.kind == ValInt) ||
		(ty.Scalar == scalarBool && value.kind == ValBool) ||
		(ty.Scalar == scalarText && value.kind == ValText) ||
		(ty.Scalar == scalarBpchar && value.kind == ValBpchar) ||
		(ty.Scalar == scalarDecimal && value.kind == ValDecimal) ||
		(ty.Scalar == scalarFloat32 && value.kind == ValFloat32) ||
		(ty.Scalar == scalarFloat64 && value.kind == ValFloat64)
	return value, ok
}

func statisticsEqualityRows(current *currentColumnStatistics, probe statisticsProbe) int64 {
	if probe.beyond != 0 {
		return 0
	}
	for _, entry := range current.mcv {
		if bytes.Equal(entry.key, probe.key) {
			return entry.rows
		}
	}
	if current.completeMCV {
		return 0
	}
	remainingNDV := int64(1)
	if current.ndv != nil && *current.ndv-int64(len(current.mcv)) > remainingNDV {
		remainingNDV = *current.ndv - int64(len(current.mcv))
	}
	return statisticsScale(current.residual, 1, remainingNDV)
}

func statisticsKeySatisfies(order int, op binaryOp) bool {
	switch op {
	case opEq:
		return order == 0
	case opNe:
		return order != 0
	case opLt:
		return order < 0
	case opLe:
		return order <= 0
	case opGt:
		return order > 0
	case opGe:
		return order >= 0
	}
	return false
}

func statisticsLessRows(current *currentColumnStatistics, probe statisticsProbe, inclusive bool) int64 {
	if probe.beyond > 0 {
		return current.nonnullRows
	}
	if probe.beyond < 0 {
		return 0
	}
	key := probe.key
	op := opLt
	if inclusive {
		op = opLe
	}
	mcvRows := int64(0)
	for _, entry := range current.mcv {
		if statisticsKeySatisfies(bytes.Compare(entry.key, key), op) {
			mcvRows = satEstimateAdd(mcvRows, entry.rows)
		}
	}
	residual := current.residual
	histogramRows := int64(0)
	if len(current.histogram) >= 2 {
		histogramRows = statisticsHistogramRows(current, residual, statisticsHistogramCDF(current, probe, inclusive))
	} else {
		histogramRows = statisticsScale(residual, selectivityInequality.numerator, selectivityInequality.denominator)
	}
	rows := satEstimateAdd(mcvRows, histogramRows)
	if rows > current.nonnullRows {
		rows = current.nonnullRows
	}
	return rows
}

func statisticsComparisonRows(current *currentColumnStatistics, op binaryOp, probe statisticsProbe) int64 {
	switch op {
	case opEq:
		return statisticsEqualityRows(current, probe)
	case opNe:
		return current.nonnullRows - statisticsEqualityRows(current, probe)
	case opLt:
		return statisticsLessRows(current, probe, false)
	case opLe:
		return statisticsLessRows(current, probe, true)
	case opGt:
		return current.nonnullRows - statisticsLessRows(current, probe, true)
	case opGe:
		return current.nonnullRows - statisticsLessRows(current, probe, false)
	}
	return 0
}

// statisticsPairedRows is the rows between two bounds on one column (statistics.md §6). A bound
// beyond the column type's range admits every non-NULL row or none, so the other one decides.
func statisticsPairedRows(current *currentColumnStatistics, lower statisticsProbe, lowerOp binaryOp, upper statisticsProbe, upperOp binaryOp) int64 {
	if lower.beyond != 0 || upper.beyond != 0 {
		return min64(statisticsComparisonRows(current, lowerOp, lower), statisticsComparisonRows(current, upperOp, upper))
	}
	mcvRows := int64(0)
	for _, entry := range current.mcv {
		if statisticsKeySatisfies(bytes.Compare(entry.key, lower.key), lowerOp) &&
			statisticsKeySatisfies(bytes.Compare(entry.key, upper.key), upperOp) {
			mcvRows = satEstimateAdd(mcvRows, entry.rows)
		}
	}
	residual := current.residual
	histogramRows := int64(0)
	if len(current.histogram) >= 2 {
		span := statisticsHistogramCDF(current, upper, upperOp == opLe) -
			statisticsHistogramCDF(current, lower, lowerOp == opGt)
		histogramRows = statisticsHistogramRows(current, residual, span)
	} else {
		histogramRows = statisticsScale(residual, selectivityPairedRange.numerator, selectivityPairedRange.denominator)
	}
	return min64(satEstimateAdd(mcvRows, histogramRows), current.nonnullRows)
}

// statisticsKeySourceProbe is statisticsLiteralProbe for a key's scan-bound source: its plan-time
// value is the constant the key encodes, so a bpchar value is its stripped text (boundSource,
// encoding.md §2.18), which keys no bpchar statistics, as in the Rust core. converted reports that
// conversion; the caller then takes no generic estimate either.
func (db *engine) statisticsKeySourceProbe(source *rExpr, rel scopeRel, column int) (probe statisticsProbe, ok, converted bool) {
	c := estimatorValue(source)
	if c == nil || c.kind != reConstBpchar {
		probe, ok = db.statisticsLiteralProbe(source, rel, column)
		return probe, ok, false
	}
	value, err := rExprConstToValue(boundSource(c))
	if err != nil {
		return statisticsProbe{}, false, true
	}
	probe, ok = db.statisticsValueProbe(value, rel, column)
	return probe, ok, true
}

// statisticsBoundSourceSelectivity is the selectivity of `column op source` for a key's scan-bound
// source (keySource, read through statisticsKeySourceProbe) or a conjunct's literal.
func (db *engine) statisticsBoundSourceSelectivity(rel scopeRel, column int, op binaryOp, source *rExpr, keySource bool) (selectivityExpr, bool) {
	current := db.currentColumnStatistics(rel, column)
	if current == nil {
		return selectivityExpr{}, false
	}
	if estimatorIsNull(source) {
		return selectivityExpr{kind: selectivityZero}, true
	}
	if source.kind == reParam {
		if rows, ok := db.statisticsParamRows(current, op, source, rel, column); ok {
			return statisticsSelectivity(rows, current.rows), true
		}
	}
	var probe statisticsProbe
	var ok bool
	if keySource {
		var converted bool
		probe, ok, converted = db.statisticsKeySourceProbe(source, rel, column)
		if converted && !ok {
			return selectivityExpr{}, false
		}
	} else {
		probe, ok = db.statisticsLiteralProbe(source, rel, column)
	}
	if !ok {
		// An unbound parameter or a runtime outer/sibling column: the generic estimate.
		if source.kind != reParam && source.kind != reColumn && source.kind != reOuterColumn ||
			op != opEq || current.ndv == nil {
			return selectivityExpr{}, false
		}
		return statisticsSelectivity(statisticsScale(current.nonnullRows, 1, max64(1, *current.ndv)), current.rows), true
	}
	return statisticsSelectivity(statisticsComparisonRows(current, op, probe), current.rows), true
}

// statisticsTightestBound reduces one side of a key's bound terms to the term the estimate reads
// (statistics.md §6): a known NULL, else the tightest term with a probe, else the first without one.
// An integer beyond the column type's range that admits every row counts only when nothing else is
// there. A side's only term is returned unread, so its parameter stays value-blind (estimator.md
// §6.1). nil means the side has no term.
func (db *engine) statisticsTightestBound(rel scopeRel, column int, terms []boundTerm, lower bool) *boundTerm {
	strict, inclusive := opLt, opLe
	if lower {
		strict, inclusive = opGt, opGe
	}
	var side []*boundTerm
	for i := range terms {
		if terms[i].op == strict || terms[i].op == inclusive {
			side = append(side, &terms[i])
		}
	}
	if len(side) == 0 {
		return nil
	}
	if len(side) == 1 {
		return side[0]
	}
	var tightest, unread *boundTerm
	var tightestKey []byte
	for _, term := range side {
		if estimatorIsNull(term.src) {
			return term
		}
		probe, ok, _ := db.statisticsKeySourceProbe(term.src, rel, column)
		if !ok {
			if unread == nil {
				unread = term
			}
			continue
		}
		if probe.beyond != 0 && (probe.beyond < 0) == lower {
			continue
		}
		order := bytes.Compare(probe.key, tightestKey)
		if !lower {
			order = -order
		}
		if tightest == nil || order > 0 || (order == 0 && term.op == strict && tightest.op != strict) {
			tightest, tightestKey = term, probe.key
		}
	}
	if tightest != nil {
		return tightest
	}
	if unread != nil {
		return unread
	}
	return side[0]
}

func (db *engine) statisticsBoundTermsSelectivity(rel scopeRel, column int, terms []boundTerm) (selectivityExpr, bool) {
	if len(terms) == 0 {
		return selectivityExpr{kind: selectivityAll}, true
	}
	for _, term := range terms {
		if term.op == opEq {
			return db.statisticsBoundSourceSelectivity(rel, column, opEq, term.src, true)
		}
	}
	lower := db.statisticsTightestBound(rel, column, terms, true)
	upper := db.statisticsTightestBound(rel, column, terms, false)
	if lower == nil || upper == nil {
		term := lower
		if term == nil {
			term = upper
		}
		return db.statisticsBoundSourceSelectivity(rel, column, term.op, term.src, true)
	}
	current := db.currentColumnStatistics(rel, column)
	lowerProbe, lowerOK, _ := db.statisticsKeySourceProbe(lower.src, rel, column)
	upperProbe, upperOK, _ := db.statisticsKeySourceProbe(upper.src, rel, column)
	if current == nil || !lowerOK || !upperOK {
		return selectivityExpr{}, false
	}
	rows := statisticsPairedRows(current, lowerProbe, lower.op, upperProbe, upper.op)
	return statisticsSelectivity(rows, current.rows), true
}

// A size filter estimates the passing population and, only when requested
// by an aggregate, the width of the surviving values (estimator.md §11.2).
type sizeFilterEstimate struct {
	selectivity selectivityExpr
	width       int64
}

// widthColumn is the flat input ordinal, or -1 for selectivity alone.
func (db *engine) estimateSizeFilter(expr *rExpr, rel scopeRel, widthColumn int) (sizeFilterEstimate, bool) {
	var size sizeFilterEstimate
	negated := expr != nil && expr.kind == reNot && expr.kreg == nil
	if negated {
		expr = expr.operand
	}
	if expr == nil || expr.kind != reCompare || expr.kreg != nil || expr.collation != nil {
		return size, false
	}
	length, bound, op := expr.lhs, expr.rhs, expr.op
	if length.kind != reScalarFunc {
		length, bound, op = bound, length, flipCompare(op)
	}
	if length.kind != reScalarFunc || (length.sfunc != sfOctetLength && length.sfunc != sfBitLength) ||
		(bound.kind != reConstInt && bound.kind != reParam) ||
		(op != opLt && op != opLe && op != opGt && op != opGe) {
		return size, false
	}
	arg := length.metadataArg()
	col, ok := statisticsColumn(arg, rel)
	if !ok || arg.level != 0 || (widthColumn >= 0 && arg.index != widthColumn) ||
		!rel.table.Columns[col].Type.IsText() || rel.cte != nil || rel.view != "" {
		return size, false
	}
	st, fact := db.currentColumnPopulation(rel, col)
	if fact != nil {
		if st.averageWidth == nil || *st.averageWidth == 0 || st.nonnullRows == 0 {
			return size, false
		}
		size.width = *st.averageWidth
	} else {
		size.width = db.wideTableDensity(rel)
		if size.width == 0 {
			return size, false
		}
		// Density alone gives a median split. Do not make the plan
		// depend on a parameter whose value cannot change that split.
		size.selectivity = statisticsSelectivity(1, 2)
		if widthColumn < 0 {
			return size, true
		}
	}
	v := estimatorValue(bound)
	if v == nil || v.kind != reConstInt || v.cInt <= 0 {
		return size, false
	}
	cut := v.cInt
	if op == opLt || op == opGe {
		cut--
	}
	if length.sfunc == sfBitLength {
		cut /= 8
	}

	if fact == nil {
		size.width = max(size.width, min(cut, int64(db.pageSize)))
	}
	high := satEstimateMul(2, size.width)
	cut = min(cut, high)
	span := high - cut
	if (op == opLt || op == opLe) != negated {
		span = satEstimateAdd(cut, 1)
		size.width = cut / 2
	} else if cut < high {
		size.width = cut + 1 + (high-cut-1)/2
	}
	if fact != nil {
		rows := ceilEstimateMulDiv(st.nonnullRows, span, satEstimateAdd(high, 1))
		size.selectivity = statisticsSelectivity(max(int64(1), rows), st.rows)
	}
	return size, true
}

func (db *engine) statisticsLeafSelectivity(expr *rExpr, rel scopeRel) (selectivityExpr, bool) {
	if expr == nil {
		return selectivityExpr{}, false
	}
	if expr.kind == reLike && !expr.negated && !expr.insensitive {
		if pattern := estimatorValue(expr.rhs); pattern != nil && pattern.kind == reConstText {
			prefix, suffix := strings.CutSuffix(pattern.cText, "%")
			if col, ok := statisticsColumn(expr.lhs, rel); ok && suffix && !strings.ContainsAny(prefix, "%_\\") {
				if st := db.currentColumnStatistics(rel, col); st != nil && len(st.mcv) == 0 && len(st.histogram) > 0 {
					first, last := st.histogram[0].Value, st.histogram[len(st.histogram)-1].Value
					if first.kind == ValText && last.kind == ValText && strings.HasPrefix(first.str(), prefix) && strings.HasPrefix(last.str(), prefix) {
						return statisticsSelectivity(st.nonnullRows, st.rows), true
					}
				}
			}
		}
	}
	if selectivity, ok := db.statisticsGinLeafSelectivity(expr, rel); ok {
		return selectivity, true
	}
	if expr.kind == reIsNull {
		column, ok := statisticsColumn(expr.operand, rel)
		if !ok {
			return selectivityExpr{}, false
		}
		current := db.currentColumnStatistics(rel, column)
		if current == nil {
			return selectivityExpr{}, false
		}
		rows := current.nullRows
		if expr.negated {
			rows = current.nonnullRows
		}
		return statisticsSelectivity(rows, current.rows), true
	}
	if expr.kind == reColumn {
		column, ok := statisticsColumn(expr, rel)
		if !ok || !rel.table.Columns[column].Type.IsBool() {
			return selectivityExpr{}, false
		}
		current := db.currentColumnStatistics(rel, column)
		probe, probeOK := db.statisticsValueProbe(BoolValue(true), rel, column)
		if current == nil || !probeOK {
			return selectivityExpr{}, false
		}
		return statisticsSelectivity(statisticsEqualityRows(current, probe), current.rows), true
	}
	// An uncorrelated IN subquery that already ran (a key-bound source, grammar.md §26) reads as the
	// folded list it stands for.
	list, isList := membershipList{flat: expr.list}, expr.kind == reInValues
	if l, ok := expr.initInList(); ok && expr.lhs != nil {
		list, isList = l, true
	}
	if isList {
		column, ok := statisticsColumn(expr.lhs, rel)
		if !ok {
			return selectivityExpr{}, false
		}
		current := db.currentColumnStatistics(rel, column)
		if current == nil {
			return selectivityExpr{}, false
		}
		seen, rows, hasNull := make(map[string]bool), int64(0), false
		for i := range list.len() {
			value := list.at(i)
			if value.kind == ValNull {
				hasNull = true
				continue
			}
			if probe, ok := db.statisticsValueProbe(value, rel, column); ok && !seen[string(probe.key)] {
				seen[string(probe.key)] = true
				rows = satEstimateAdd(rows, statisticsEqualityRows(current, probe))
				if rows > current.nonnullRows {
					rows = current.nonnullRows
				}
			}
		}
		if expr.negated {
			if hasNull {
				rows = 0
			} else {
				rows = current.nonnullRows - rows
			}
		}
		return statisticsSelectivity(rows, current.rows), true
	}
	if estimatorAnyArray(expr) && (expr.elemExact || expr.elemPromoted) {
		return db.statisticsAnyArraySelectivity(expr, rel)
	}
	if estimatorNotAllArray(expr) && (expr.elemExact || expr.elemPromoted) {
		return db.statisticsNotAllArraySelectivity(expr, rel)
	}
	if size, ok := db.estimateSizeFilter(expr, rel, -1); ok {
		return size.selectivity, true
	}
	column, op, literal, ok := statisticsComparison(expr, rel)
	if !ok {
		return selectivityExpr{}, false
	}
	current := db.currentColumnStatistics(rel, column)
	if current == nil {
		return selectivityExpr{}, false
	}
	if estimatorIsNull(literal) {
		return selectivityExpr{kind: selectivityZero}, true
	}
	rows, ok := db.statisticsLiteralRows(current, op, literal, rel, column)
	if !ok {
		return selectivityExpr{}, false
	}
	return statisticsSelectivity(rows, current.rows), true
}

// statisticsAnyArraySelectivity estimates `column = ANY(array)` from column statistics
// (statistics.md §6): the IN-list rule over the array's estimator elements — each distinct non-NULL
// element by statistics key adds its equality rows, a NULL element adds none, and an element of
// unknown value adds the NDV average. A promoted element type converts each known element to the
// column's type first, so an element no value can equal adds none.
func (db *engine) statisticsAnyArraySelectivity(expr *rExpr, rel scopeRel) (selectivityExpr, bool) {
	current, rows, _, ok := db.statisticsArrayEqualityRows(expr, rel)
	if !ok {
		return selectivityExpr{}, false
	}
	return statisticsSelectivity(rows, current.rows), true
}

// statisticsNotAllArraySelectivity estimates `column <> ALL(array)` from column statistics
// (statistics.md §6): the non-NULL rows outside the `= ANY` rows, or none when the array is NULL or
// holds a known NULL element.
func (db *engine) statisticsNotAllArraySelectivity(expr *rExpr, rel scopeRel) (selectivityExpr, bool) {
	current, rows, hasNull, ok := db.statisticsArrayEqualityRows(expr, rel)
	if !ok {
		return selectivityExpr{}, false
	}
	if hasNull || estimatorNullArray(expr.rhs) {
		return statisticsSelectivity(0, current.rows), true
	}
	return statisticsSelectivity(current.nonnullRows-rows, current.rows), true
}

// statisticsArrayEqualityRows is the `column = ANY(array)` row count from column statistics, and
// whether the array holds a known NULL element.
func (db *engine) statisticsArrayEqualityRows(expr *rExpr, rel scopeRel) (current *currentColumnStatistics, rows int64, hasNull bool, ok bool) {
	column, ok := statisticsColumn(expr.lhs, rel)
	if !ok {
		return nil, 0, false, false
	}
	current = db.currentColumnStatistics(rel, column)
	if current == nil {
		return nil, 0, false, false
	}
	seen := make(map[string]bool)
	keyType := rel.table.Columns[column].Type.Scalar
	for _, elem := range estimatorArrayElements(expr.rhs) {
		if estimatorIsNull(elem) {
			hasNull = true
			continue
		}
		if expr.elemPromoted {
			if elem = estimatorPointElement(keyType, elem); estimatorIsNull(elem) {
				continue // a value no column value can equal
			}
		}
		if probe, ok := db.statisticsLiteralProbe(elem, rel, column); ok {
			if !seen[string(probe.key)] {
				seen[string(probe.key)] = true
				rows = satEstimateAdd(rows, statisticsEqualityRows(current, probe))
			}
		} else {
			if current.ndv == nil {
				return nil, 0, false, false
			}
			rows = satEstimateAdd(rows, statisticsScale(current.nonnullRows, 1, max64(1, *current.ndv)))
		}
		if rows > current.nonnullRows {
			rows = current.nonnullRows
		}
	}
	return current, rows, hasNull, true
}

func collectStatisticsEqualityDisjunction(expr *rExpr, rel scopeRel, column *int, set *bool, literals *[]*rExpr) bool {
	if expr.kind == reOr {
		return collectStatisticsEqualityDisjunction(expr.lhs, rel, column, set, literals) &&
			collectStatisticsEqualityDisjunction(expr.rhs, rel, column, set, literals)
	}
	if expr.kind == reInList {
		for _, operand := range expr.sargs {
			if !collectStatisticsEqualityDisjunction(operand, rel, column, set, literals) {
				return false
			}
		}
		return true
	}
	candidate, op, literal, ok := statisticsComparison(expr, rel)
	if !ok || op != opEq || *set && *column != candidate {
		return false
	}
	*column, *set = candidate, true
	*literals = append(*literals, literal)
	return true
}

// statisticsEqualityDisjunctionSelectivityOver is the statistics estimate of the OR of exprs, in
// order — a reInList prefix is its operands (the plan-level estimate).
func (db *engine) statisticsEqualityDisjunctionSelectivityOver(exprs []*rExpr, rel scopeRel) (selectivityExpr, bool) {
	column, set := 0, false
	var literals []*rExpr
	for _, expr := range exprs {
		if !collectStatisticsEqualityDisjunction(expr, rel, &column, &set, &literals) {
			return selectivityExpr{}, false
		}
	}
	if !set {
		return selectivityExpr{}, false
	}
	current := db.currentColumnStatistics(rel, column)
	if current == nil {
		return selectivityExpr{}, false
	}
	seen, matched := make(map[string]bool), int64(0)
	for _, literal := range literals {
		if estimatorIsNull(literal) {
			continue
		}
		if probe, ok := db.statisticsLiteralProbe(literal, rel, column); ok {
			if !seen[string(probe.key)] {
				seen[string(probe.key)] = true
				matched = satEstimateAdd(matched, statisticsEqualityRows(current, probe))
			}
		} else if literal.kind == reParam {
			if current.ndv == nil {
				return selectivityExpr{}, false
			}
			matched = satEstimateAdd(matched, statisticsScale(current.nonnullRows, 1, max64(1, *current.ndv)))
		}
		if matched > current.nonnullRows {
			matched = current.nonnullRows
		}
	}
	return statisticsSelectivity(matched, current.rows), true
}

func (db *engine) statisticsNegatedPairedRangeSelectivity(lhs, rhs *rExpr, rel scopeRel) (selectivityExpr, bool) {
	aColumn, aOp, aLiteral, aOK := statisticsComparison(lhs, rel)
	bColumn, bOp, bLiteral, bOK := statisticsComparison(rhs, rel)
	if !aOK || !bOK || aColumn != bColumn {
		return selectivityExpr{}, false
	}
	lowerOp, lowerLiteral, upperOp, upperLiteral := aOp, aLiteral, bOp, bLiteral
	if aOp != opGt && aOp != opGe {
		lowerOp, lowerLiteral, upperOp, upperLiteral = bOp, bLiteral, aOp, aLiteral
	}
	if lowerOp != opGt && lowerOp != opGe || upperOp != opLt && upperOp != opLe {
		return selectivityExpr{}, false
	}
	lowerNull, upperNull := estimatorIsNull(lowerLiteral), estimatorIsNull(upperLiteral)
	if lowerNull || upperNull {
		if lowerNull && upperNull {
			return selectivityExpr{kind: selectivityZero}, true
		}
		if lowerNull {
			op := opGe
			if upperOp == opLe {
				op = opGt
			}
			return db.statisticsBoundSourceSelectivity(rel, aColumn, op, upperLiteral, false)
		}
		op := opLe
		if lowerOp == opGe {
			op = opLt
		}
		return db.statisticsBoundSourceSelectivity(rel, aColumn, op, lowerLiteral, false)
	}
	current := db.currentColumnStatistics(rel, aColumn)
	positive, ok := db.statisticsPairedRangeSelectivity(lhs, rhs, rel)
	if current == nil || !ok {
		return selectivityExpr{}, false
	}
	return statisticsSelectivity(current.nonnullRows-estimateSelectivity(positive, current.rows), current.rows), true
}

func (db *engine) statisticsNegatedLeafSelectivity(expr *rExpr, rel scopeRel) (selectivityExpr, bool) {
	column, set := 0, false
	var literals []*rExpr
	if collectStatisticsEqualityDisjunction(expr, rel, &column, &set, &literals) && set {
		current := db.currentColumnStatistics(rel, column)
		if current == nil {
			return selectivityExpr{}, false
		}
		seen, matched, hasNull := make(map[string]bool), int64(0), false
		for _, literal := range literals {
			if estimatorIsNull(literal) {
				hasNull = true
			} else if probe, ok := db.statisticsLiteralProbe(literal, rel, column); ok {
				if !seen[string(probe.key)] {
					seen[string(probe.key)] = true
					matched = satEstimateAdd(matched, statisticsEqualityRows(current, probe))
				}
			} else if literal.kind == reParam {
				if current.ndv == nil {
					return selectivityExpr{}, false
				}
				matched = satEstimateAdd(matched, statisticsScale(current.nonnullRows, 1, max64(1, *current.ndv)))
			}
			if matched > current.nonnullRows {
				matched = current.nonnullRows
			}
		}
		rows := int64(0)
		if !hasNull {
			rows = current.nonnullRows - matched
		}
		return statisticsSelectivity(rows, current.rows), true
	}
	if expr.kind == reAnd {
		if estimate, ok := db.statisticsNegatedPairedRangeSelectivity(expr.lhs, expr.rhs, rel); ok {
			return estimate, true
		}
	}
	if column, op, literal, ok := statisticsComparison(expr, rel); ok {
		current := db.currentColumnStatistics(rel, column)
		if current == nil {
			return selectivityExpr{}, false
		}
		if estimatorIsNull(literal) {
			return selectivityExpr{kind: selectivityZero}, true
		}
		rows, ok := db.statisticsLiteralRows(current, op, literal, rel, column)
		if !ok {
			return selectivityExpr{}, false
		}
		return statisticsSelectivity(current.nonnullRows-rows, current.rows), true
	}
	if expr.kind == reColumn {
		column, ok := statisticsColumn(expr, rel)
		if !ok || !rel.table.Columns[column].Type.IsBool() {
			return selectivityExpr{}, false
		}
		current := db.currentColumnStatistics(rel, column)
		probe, probeOK := db.statisticsValueProbe(BoolValue(true), rel, column)
		if current == nil || !probeOK {
			return selectivityExpr{}, false
		}
		return statisticsSelectivity(current.nonnullRows-statisticsEqualityRows(current, probe), current.rows), true
	}
	return selectivityExpr{}, false
}

func (db *engine) statisticsPairedRangeSelectivity(lhs, rhs *rExpr, rel scopeRel) (selectivityExpr, bool) {
	// The caller paired opposing bounds on the same expression. A size
	// range has no histogram of its own, so combine its leaf estimates.
	if a, ok := db.estimateSizeFilter(lhs, rel, -1); ok {
		if b, ok := db.estimateSizeFilter(rhs, rel, -1); ok {
			return a.selectivity.And(b.selectivity), true
		}
		return selectivityExpr{}, false
	}
	aColumn, aOp, aLiteral, aOK := statisticsComparison(lhs, rel)
	bColumn, bOp, bLiteral, bOK := statisticsComparison(rhs, rel)
	if !aOK || !bOK || aColumn != bColumn {
		return selectivityExpr{}, false
	}
	lowerOp, lowerLiteral, upperOp, upperLiteral := aOp, aLiteral, bOp, bLiteral
	if aOp != opGt && aOp != opGe {
		lowerOp, lowerLiteral, upperOp, upperLiteral = bOp, bLiteral, aOp, aLiteral
	}
	if lowerOp != opGt && lowerOp != opGe || upperOp != opLt && upperOp != opLe {
		return selectivityExpr{}, false
	}
	lowerProbe, lowerOK := db.statisticsLiteralProbe(lowerLiteral, rel, aColumn)
	upperProbe, upperOK := db.statisticsLiteralProbe(upperLiteral, rel, aColumn)
	current := db.currentColumnStatistics(rel, aColumn)
	if !lowerOK || !upperOK || current == nil {
		return selectivityExpr{}, false
	}
	rows := statisticsPairedRows(current, lowerProbe, lowerOp, upperProbe, upperOp)
	return statisticsSelectivity(rows, current.rows), true
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

type statisticsSample struct {
	priority  uint64
	ordinal   uint64
	nonnull   bool
	oversized bool
	retained  *statisticsValue
}

// sampleHeap is a max-heap by (priority, ordinal): the worst retained row is at index zero.
type sampleHeap []statisticsSample

func (h sampleHeap) Len() int { return len(h) }
func (h sampleHeap) Less(i, j int) bool {
	if h[i].priority != h[j].priority {
		return h[i].priority > h[j].priority
	}
	return h[i].ordinal > h[j].ordinal
}
func (h sampleHeap) Swap(i, j int) { h[i], h[j] = h[j], h[i] }
func (h *sampleHeap) Push(x any)   { *h = append(*h, x.(statisticsSample)) }
func (h *sampleHeap) Pop() any     { old := *h; x := old[len(old)-1]; *h = old[:len(old)-1]; return x }

type uint64MaxHeap []uint64

func (h uint64MaxHeap) Len() int           { return len(h) }
func (h uint64MaxHeap) Less(i, j int) bool { return h[i] > h[j] }
func (h uint64MaxHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *uint64MaxHeap) Push(x any)        { *h = append(*h, x.(uint64)) }
func (h *uint64MaxHeap) Pop() any          { old := *h; x := old[len(old)-1]; *h = old[:len(old)-1]; return x }

// statisticsHash is stats_hash (statistics.md §4.0): FNV-1a-64 finished by splitmix64's finalizer,
// so the row-sample priority and the KMV state see a uniform hash even over short, structured keys.
func statisticsHash(b []byte) uint64 {
	h := uint64(0xcbf29ce484222325)
	for _, c := range b {
		h ^= uint64(c)
		h *= 0x100000001b3
	}
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	h *= 0x94d049bb133111eb
	return h ^ (h >> 31)
}

// statisticsDistributionEligible reports a column type with a distribution (statistics.md §4): not
// a container, not a scalar without an equality (json, jsonpath: layout-classes.md §13.3 item 4),
// and not the jsonb class, which has an equality and no distribution form yet — kept by name of the
// class (§13.7 7j item 3).
func statisticsDistributionEligible(ty dataType) bool {
	if ty.IsComposite() || ty.IsRecord() || ty.IsArray() || ty.isScalar() && ty.Scalar.equalityNone() ||
		ty.hostPath() && hostClassOfCode[ty.Host.ClassCode] == layoutJsonb {
		return false
	}
	if e := ty.hostEntry(); e != nil && e.inline && !e.comparable() {
		// A built-in with no scalar member whose inline values have no equality (json,
		// builtin-registration.md §3.6 item 5) has no key, as its scalar had none.
		return false
	}
	return true // every remaining scalar plus range has a canonical comparison key
}

func statisticsSampleLess(a, b statisticsSample) bool {
	return a.priority < b.priority || (a.priority == b.priority && a.ordinal < b.ordinal)
}

func retainStatisticsSample(h *sampleHeap, row statisticsSample) {
	if h.Len() < statisticsSampleRows {
		heap.Push(h, row)
	} else if statisticsSampleLess(row, (*h)[0]) {
		heap.Pop(h)
		heap.Push(h, row)
	}
}

// Return true only after observing a distinct hash beyond the exact-count capacity.
func retainStatisticsKMV(h *uint64MaxHeap, seen map[uint64]bool, hash uint64) bool {
	if seen[hash] {
		return false
	}
	if h.Len() < statisticsKMVHashes {
		heap.Push(h, hash)
		seen[hash] = true
		return false
	}
	if hash < (*h)[0] {
		removed := heap.Pop(h).(uint64)
		delete(seen, removed)
		heap.Push(h, hash)
		seen[hash] = true
	}
	return true
}

func statisticsKMVCount(h uint64MaxHeap, nonnull int64, overflow bool) int64 {
	if !overflow {
		return int64(len(h))
	}
	numerator := new(big.Int).Lsh(big.NewInt(statisticsKMVHashes-1), 64)
	denominator := new(big.Int).SetUint64(h[0])
	denominator.Add(denominator, big.NewInt(1))
	quotient, remainder := new(big.Int), new(big.Int)
	quotient.QuoRem(numerator, denominator, remainder)
	if remainder.Sign() != 0 {
		quotient.Add(quotient, big.NewInt(1))
	}
	lower := big.NewInt(statisticsKMVHashes + 1)
	if quotient.Cmp(lower) < 0 {
		quotient.Set(lower)
	}
	upper := big.NewInt(nonnull)
	if quotient.Cmp(upper) > 0 {
		quotient.Set(upper)
	}
	return quotient.Int64()
}

type statisticsGroup struct {
	value     statisticsValue
	frequency uint32
}

func finishStatisticsDistribution(sample sampleHeap, analyzedRows, distinctCount int64) (uint32, []statisticsMCV, []statisticsValue) {
	sampleNonNull := uint32(0)
	hasOversized := false
	retained := make([]statisticsValue, 0, len(sample))
	for _, row := range sample {
		if row.nonnull {
			sampleNonNull++
			hasOversized = hasOversized || row.oversized
		}
		if row.retained != nil {
			retained = append(retained, *row.retained)
		}
	}
	if sampleNonNull == 0 {
		return 0, nil, nil
	}
	sort.Slice(retained, func(i, j int) bool { return bytes.Compare(retained[i].Key, retained[j].Key) < 0 })
	groups := make([]statisticsGroup, 0, len(retained))
	for _, value := range retained {
		if len(groups) > 0 && bytes.Equal(groups[len(groups)-1].value.Key, value.Key) {
			groups[len(groups)-1].frequency++
		} else {
			groups = append(groups, statisticsGroup{value: value, frequency: 1})
		}
	}
	allGroups := analyzedRows <= statisticsSampleRows && !hasOversized && len(groups) <= statisticsMCVEntries
	selected := make([]statisticsGroup, 0, len(groups))
	for _, group := range groups {
		if allGroups || (group.frequency >= 2 && int64(group.frequency)*distinctCount > int64(sampleNonNull)) {
			selected = append(selected, group)
		}
	}
	sort.Slice(selected, func(i, j int) bool {
		if selected[i].frequency != selected[j].frequency {
			return selected[i].frequency > selected[j].frequency
		}
		return bytes.Compare(selected[i].value.Key, selected[j].value.Key) < 0
	})
	if len(selected) > statisticsMCVEntries {
		selected = selected[:statisticsMCVEntries]
	}
	selectedKeys := make(map[string]bool, len(selected))
	mcv := make([]statisticsMCV, len(selected))
	for i, group := range selected {
		selectedKeys[string(group.value.Key)] = true
		mcv[i] = statisticsMCV{Value: group.value, Frequency: group.frequency}
	}
	if hasOversized {
		return sampleNonNull, mcv, nil
	}
	remaining := make([]statisticsValue, 0, len(retained))
	for _, group := range groups {
		if selectedKeys[string(group.value.Key)] {
			continue
		}
		for i := uint32(0); i < group.frequency; i++ {
			remaining = append(remaining, group.value)
		}
	}
	if len(remaining) < 2 {
		return sampleNonNull, mcv, nil
	}
	boundCount := statisticsHistogramBounds
	if len(remaining) < boundCount {
		boundCount = len(remaining)
	}
	histogram := make([]statisticsValue, boundCount)
	for i := range histogram {
		rank := i * (len(remaining) - 1) / (boundCount - 1)
		histogram[i] = remaining[rank]
	}
	return sampleNonNull, mcv, histogram
}

func (db *engine) executeAnalyze(analyze *analyzeStmt) (outcome, error) {
	if err := db.checkAttachmentWritable(analyze.DB); err != nil {
		return outcome{}, err
	}
	if isCatalogRelName(analyze.Name) {
		return outcome{}, newError(WrongObjectType, "cannot modify system relation "+analyze.Name)
	}
	table, ok := db.lkpTableScoped(analyze.DB, analyze.Name)
	// ANALYZE of a view is a no-op success (views.md §2; PostgreSQL also warns).
	if !ok && (analyze.DB == nil || *analyze.DB == "main") && db.isView(analyze.Name) {
		return outcome{Kind: outcomeStatement}, nil
	}
	if !ok {
		return outcome{}, newError(UndefinedTable, "table does not exist: "+analyze.Name)
	}
	columns := make([]int, 0, len(table.Columns))
	seen := map[string]bool{}
	if len(analyze.Columns) == 0 {
		for i := range table.Columns {
			columns = append(columns, i)
		}
	} else {
		for _, name := range analyze.Columns {
			key := name
			if seen[key] {
				return outcome{}, newError(DuplicateColumn, "column "+name+" appears more than once")
			}
			seen[key] = true
			column := -1
			for i := range table.Columns {
				if table.Columns[i].Name == name {
					column = i
					break
				}
			}
			if column < 0 {
				return outcome{}, newError(UndefinedColumn, "column does not exist: "+name)
			}
			columns = append(columns, column)
		}
	}
	// A virtual generated column has no stored values to collect (generated-columns.md §8).
	columns = slices.DeleteFunc(columns, func(c int) bool { return isVirtual(&table.Columns[c]) })
	store := db.lkpStoreScoped(analyze.DB, analyze.Name).clone()
	colls := db.columnCollationsScoped(analyze.DB, table.Name, table.Columns)
	meter := db.session.newMeter()
	type fact struct {
		column     int
		statistics *columnStatistics
	}
	facts := make([]fact, 0, len(columns))
	for _, column := range columns {
		meter.Charge(costs.PageRead * int64(store.NodeCount()))
		eligible := statisticsDistributionEligible(table.Columns[column].Type)
		termOpclass, _ := ginOpclassFor(table.Columns[column].Type)
		termsEligible := termEligible(store.columnType(column))
		var terms termCounter
		scan := store.storeScan(unboundedBound(), false)
		sample := &sampleHeap{}
		kmv := &uint64MaxHeap{}
		kmvSeen := map[uint64]bool{}
		kmvOverflow := false
		analyzedRows, nullCount, widthSum := int64(0), int64(0), int64(0)
		mask := make([]bool, len(table.Columns))
		mask[column] = true
		for {
			storageKey, row, ok, err := scan.next()
			if err != nil {
				return outcome{}, err
			}
			if !ok {
				break
			}
			if err := meter.Step(); err != nil {
				return outcome{}, err
			}
			pages, slabs := store.statisticsScanUnits(storageKey, row, column)
			meter.Charge(costs.PageRead*int64(pages) + costs.ValueDecompress*int64(slabs) + costs.StorageRowRead)
			row, err = scan.resolveColumns(row, mask)
			if err != nil {
				return outcome{}, err
			}
			value := row[column]
			priority, ordinal := statisticsHash(storageKey), uint64(analyzedRows)
			if analyzedRows < math.MaxInt64 {
				analyzedRows++
			}
			if value.kind == ValNull {
				if nullCount < math.MaxInt64 {
					nullCount++
				}
				meter.Charge(costs.StatisticsValue)
				retainStatisticsSample(sample, statisticsSample{priority: priority, ordinal: ordinal})
				continue
			}
			encoded := encodeValue(store.columnType(column).valueType(), value)
			bodyLen := len(encoded) - 1
			var key []byte
			if eligible {
				key, err = encodeTypedKey(table.Columns[column].Type, value, colls[column])
				if err != nil {
					return outcome{}, err
				}
			}
			width := bodyLen
			if eligible {
				width = len(key)
			}
			if int64(width) > math.MaxInt64-widthSum {
				widthSum = math.MaxInt64
			} else {
				widthSum += int64(width)
			}
			meter.Charge(costs.StatisticsValue * int64(max(1, width)))
			if eligible {
				kmvOverflow = retainStatisticsKMV(kmv, kmvSeen, statisticsHash(key)) || kmvOverflow
			}
			if termsEligible {
				resident, err := residentValue(value)
				if err != nil {
					return outcome{}, err
				}
				valueTerms, err := ginValueTerms(termOpclass, store.columnType(column), resident)
				if err != nil {
					return outcome{}, err
				}
				for _, term := range valueTerms {
					meter.Charge(costs.StatisticsValue * int64(max(1, len(term))))
					terms.add(term)
				}
			}
			oversized := bodyLen > statisticsMaxValueBytes || (eligible && len(key) > statisticsMaxValueBytes)
			var retained *statisticsValue
			if eligible && !oversized {
				retained = &statisticsValue{Value: value, Key: append([]byte(nil), key...)}
			}
			retainStatisticsSample(sample, statisticsSample{priority: priority, ordinal: ordinal, nonnull: true, oversized: oversized, retained: retained})
		}
		if err := meter.Step(); err != nil {
			return outcome{}, err
		}
		nonnull := analyzedRows - nullCount
		var distinct *int64
		sampleNonNull := uint32(0)
		var mcv []statisticsMCV
		var histogram []statisticsValue
		if eligible {
			n := statisticsKMVCount(*kmv, nonnull, kmvOverflow)
			distinct = &n
			sampleNonNull, mcv, histogram = finishStatisticsDistribution(*sample, analyzedRows, n)
		} else {
			for _, row := range *sample {
				if row.nonnull {
					sampleNonNull++
				}
			}
		}
		facts = append(facts, fact{column: column, statistics: &columnStatistics{
			AnalyzedRows: analyzedRows, NullCount: nullCount, WidthSum: widthSum,
			DistinctCount: distinct, SampleRows: uint32(len(*sample)), SampleNonNullRows: sampleNonNull,
			MCV: mcv, Histogram: histogram,
		}})
		if termsEligible {
			facts[len(facts)-1].statistics.Terms = terms.finish()
		}
	}
	database := "main"
	if analyze.DB == nil {
		if db.isTempTable(analyze.Name) {
			database = "temp"
		}
	} else {
		database = *analyze.DB
	}
	var target *snapshot
	switch database {
	case "temp":
		db.session.tx.tempDirty = true
		target = db.session.tx.tempWorking
	case "main":
		target = db.working()
	default:
		target = db.attachWriteSnap(database)
	}
	for _, fact := range facts {
		target.putColumnStatistics(table.Name, fact.column, fact.statistics)
	}
	if database != "temp" {
		target.bumpEstimatorRevision(table.Name)
	}
	return outcome{Kind: outcomeStatement, Cost: meter.Accrued, RowsAffected: 0, HasRowsAffected: true}, nil
}
