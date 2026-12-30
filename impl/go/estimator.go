package jed

import (
	"fmt"
	"math/bits"
	"slices"
	"strings"
)

// Hand-written deterministic Path-B estimator arithmetic. Shared data is generated into
// estimator_constants.go; this control flow intentionally remains native in every core.

type selectivityKind uint8

const (
	selectivityAll selectivityKind = iota
	selectivityZero
	selectivityUnique
	selectivityFractionKind
	selectivityNot
	selectivityAnd
	selectivityOr
)

type selectivityExpr struct {
	kind     selectivityKind
	fraction estimatorFraction
	lhs      *selectivityExpr
	rhs      *selectivityExpr
}

func fractionSelectivity(f estimatorFraction) selectivityExpr {
	return selectivityExpr{kind: selectivityFractionKind, fraction: f}
}

func (s selectivityExpr) And(rhs selectivityExpr) selectivityExpr {
	return selectivityExpr{kind: selectivityAnd, lhs: &s, rhs: &rhs}
}

func (s selectivityExpr) Or(rhs selectivityExpr) selectivityExpr {
	return selectivityExpr{kind: selectivityOr, lhs: &s, rhs: &rhs}
}

func (s selectivityExpr) Not() selectivityExpr {
	return selectivityExpr{kind: selectivityNot, lhs: &s}
}

func satEstimateAdd(a, b int64) int64 {
	if a < 0 || b < 0 || a > maxEstimate-b {
		return maxEstimate
	}
	return a + b
}

func satEstimateMul(a, b int64) int64 {
	if a < 0 || b < 0 || (a != 0 && b > maxEstimate/a) {
		return maxEstimate
	}
	return a * b
}

// ceilEstimateMulDiv saturates the quotient, keeping the product exact even for high fan-out.
func ceilEstimateMulDiv(a, b, d int64) int64 {
	if a <= 0 || b <= 0 || d <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(a), uint64(b))
	if hi >= uint64(d) {
		return maxEstimate
	}
	q, r := bits.Div64(hi, lo, uint64(d))
	if q >= uint64(maxEstimate) {
		return maxEstimate
	}
	if r != 0 {
		q++
	}
	return int64(q)
}

// scaleEstimateCeil computes ceil(n*numerator/denominator) without a wider intermediate.
func scaleEstimateCeil(n int64, f estimatorFraction) int64 {
	if n <= 0 || f.numerator <= 0 {
		return 0
	}
	q, r := n/f.denominator, n%f.denominator
	whole := satEstimateMul(q, f.numerator)
	tailProduct := satEstimateMul(r, f.numerator)
	tail := tailProduct / f.denominator
	if tailProduct%f.denominator != 0 {
		tail++
	}
	return satEstimateAdd(whole, tail)
}

func estimateSelectivity(s selectivityExpr, inputRows int64) int64 {
	n := inputRows
	if n < 0 {
		n = 0
	} else if n > maxEstimate {
		n = maxEstimate
	}
	switch s.kind {
	case selectivityAll:
		return n
	case selectivityZero:
		return 0
	case selectivityUnique:
		if n > 0 {
			return 1
		}
		return 0
	case selectivityFractionKind:
		return scaleEstimateCeil(n, s.fraction)
	case selectivityNot:
		return n - estimateSelectivity(*s.lhs, n)
	case selectivityAnd:
		return estimateSelectivity(*s.rhs, estimateSelectivity(*s.lhs, n))
	case selectivityOr:
		rows := satEstimateAdd(estimateSelectivity(*s.lhs, n), estimateSelectivity(*s.rhs, n))
		if rows > n {
			return n
		}
		return rows
	default:
		panic("unknown selectivity kind")
	}
}

func estimatorSelectivityClass(class string) selectivityExpr {
	switch class {
	case "equality":
		return fractionSelectivity(selectivityEquality)
	case "inequality":
		return fractionSelectivity(selectivityInequality)
	case "paired_range":
		return fractionSelectivity(selectivityPairedRange)
	case "null_test":
		return fractionSelectivity(selectivityNullTest)
	case "match":
		return fractionSelectivity(selectivityMatch)
	case "matching":
		return fractionSelectivity(selectivityMatching)
	case "boolean":
		return fractionSelectivity(selectivityBoolean)
	default:
		return fractionSelectivity(selectivityOpaque)
	}
}

type candidateEstimate struct {
	accessPages int64 // before any table lookups, even if the total saturates
	rows        int64
	units       [estimatorUnitCount]int64
	cost        int64
	tieKey      string
	// empty marks a candidate whose access predicate structurally selects no row (estimator.md §9.1):
	// it wins an exact cost tie, since it reads nothing at run time.
	empty bool
}

// planEstimate is P5's cumulative estimate for one rendered plan node. logicalRows carries the
// unbounded logical population alongside the rows physically delivered by a selected access path;
// it prevents a residual predicate used as an access bound from being selectivity-folded twice.
type planEstimate struct {
	rows        int64
	logicalRows int64
	units       [estimatorUnitCount]int64
}

func (e planEstimate) cost() int64 {
	var cost int64
	for i, count := range e.units {
		if count == 0 {
			continue
		}
		cost = satEstimateAdd(cost, satEstimateMul(count, estimatorUnitWeights[i]))
	}
	return cost
}

func addPlanEstimates(lhs, rhs planEstimate) planEstimate {
	out := lhs
	for i := range out.units {
		out.units[i] = satEstimateAdd(out.units[i], rhs.units[i])
	}
	return out
}

func repeatPlanEstimate(e planEstimate, n int64) planEstimate {
	n = clampEstimate(n)
	out := e
	out.rows = satEstimateMul(out.rows, n)
	out.logicalRows = satEstimateMul(out.logicalRows, n)
	for i := range out.units {
		out.units[i] = satEstimateMul(out.units[i], n)
	}
	return out
}

func addPlanUnit(e *planEstimate, unit int, count int64) {
	e.units[unit] = satEstimateAdd(e.units[unit], clampEstimate(count))
}

type estimatedPlan struct {
	root  planEstimate
	nodes []planEstimate // pre-order, exactly matching spec/design/explain.md's renderer
}

func leafEstimatedPlan(e planEstimate) estimatedPlan {
	return estimatedPlan{root: e, nodes: []planEstimate{e}}
}

func wrapEstimatedPlan(child estimatedPlan, rows, logicalRows int64, local [estimatorUnitCount]int64) estimatedPlan {
	root := child.root
	root.rows = clampEstimate(rows)
	root.logicalRows = clampEstimate(logicalRows)
	for i, count := range local {
		root.units[i] = satEstimateAdd(root.units[i], count)
	}
	nodes := make([]planEstimate, 1, len(child.nodes)+1)
	nodes[0] = root
	nodes = append(nodes, child.nodes...)
	return estimatedPlan{root: root, nodes: nodes}
}

func parentEstimatedPlan(root planEstimate, children ...estimatedPlan) estimatedPlan {
	nodes := []planEstimate{root}
	for _, child := range children {
		nodes = append(nodes, child.nodes...)
	}
	return estimatedPlan{root: root, nodes: nodes}
}

func addEstimatedRoot(plan *estimatedPlan, unit int, count int64) {
	addPlanUnit(&plan.root, unit, count)
	plan.nodes[0] = plan.root
}

type candidateEstimateInputs struct {
	kind        string
	indexName   string
	scanRows    int64
	outputRows  int64
	accessPages int64
	tableHeight int64
	filterNodes int64
	accessWork  int64
	// pointProbes is a PK candidate's point descents (cost.md §3 "index_fetch", estimator.md §8.1):
	// 1 for a whole-key equality, the point count of an interval set whose points are whole keys,
	// else 0.
	pointProbes  int64
	producesRows bool
}

func clampEstimate(v int64) int64 {
	if v < 0 {
		return 0
	}
	if v > maxEstimate {
		return maxEstimate
	}
	return v
}

func candidateTieKey(kind, indexName string) string {
	rank := len(estimatorAccessPathOrder)
	for i, candidate := range estimatorAccessPathOrder {
		if candidate == kind {
			rank = i
			break
		}
	}
	return fmt.Sprintf("%d:%s", rank, indexName)
}

func estimateCandidate(input candidateEstimateInputs) candidateEstimate {
	scanRows := clampEstimate(input.scanRows)
	outputRows := clampEstimate(input.outputRows)
	var units [estimatorUnitCount]int64
	units[estimatorUnitStorageRowRead] = scanRows
	units[estimatorUnitPageRead] = clampEstimate(input.accessPages)
	if input.kind == "btree" || input.kind == "gist" || input.kind == "gin" || input.kind == "index_interval" {
		units[estimatorUnitPageRead] = satEstimateAdd(
			units[estimatorUnitPageRead],
			satEstimateMul(scanRows, clampEstimate(input.tableHeight)),
		)
		units[estimatorUnitIndexFetch] = scanRows
	}
	if input.kind == "pk" || input.kind == "pk_interval" {
		units[estimatorUnitIndexFetch] = clampEstimate(input.pointProbes)
	}
	units[estimatorUnitOperatorEval] = satEstimateMul(scanRows, clampEstimate(input.filterNodes))
	if input.producesRows {
		units[estimatorUnitRowProduced] = outputRows
	}
	if input.kind == "gin" {
		units[estimatorUnitGinEntry] = clampEstimate(input.accessWork)
	}
	if input.kind == "gist" {
		units[estimatorUnitGistDescent] = clampEstimate(input.accessWork)
	}
	cost := int64(0)
	for i, count := range units {
		cost = satEstimateAdd(cost, satEstimateMul(count, estimatorUnitWeights[i]))
	}
	return candidateEstimate{
		rows: outputRows, units: units, cost: cost, accessPages: clampEstimate(input.accessPages),
		tieKey: candidateTieKey(input.kind, input.indexName),
	}
}

func predicateSelectivity(expr *rExpr) selectivityExpr {
	if expr == nil {
		return selectivityExpr{kind: selectivityAll}
	}
	switch expr.kind {
	case reConstBool:
		if expr.cBool {
			return selectivityExpr{kind: selectivityAll}
		}
		return selectivityExpr{kind: selectivityZero}
	case reConstNull:
		return selectivityExpr{kind: selectivityZero}
	case reAnd:
		var conjuncts []*rExpr
		flattenEstimatorBoolean(expr, reAnd, &conjuncts)
		if estimatorConjunctionContradictory(conjuncts) {
			return selectivityExpr{kind: selectivityZero}
		}
		used := make([]bool, len(conjuncts))
		result := selectivityExpr{kind: selectivityAll}
		for i, conjunct := range conjuncts {
			if used[i] {
				continue
			}
			paired := false
			for j := i + 1; j < len(conjuncts); j++ {
				if !used[j] && pairedRangeConjunction(conjunct, conjuncts[j]) {
					used[j], paired = true, true
					break
				}
			}
			if paired {
				result = result.And(fractionSelectivity(selectivityPairedRange))
			} else {
				result = result.And(predicateSelectivity(conjunct))
			}
		}
		return result
	case reOr, reInList:
		var disjuncts []*rExpr
		flattenEstimatorBoolean(expr, reOr, &disjuncts)
		parts := make([]selectivityExpr, 0, len(disjuncts))
		duplicates := estimatorDuplicateEqualities(disjuncts)
		for i, disjunct := range disjuncts {
			if duplicates[i] {
				continue
			}
			parts = append(parts, predicateSelectivity(disjunct))
		}
		// The OR rule's capped sum is associative: a balanced fold keeps a long IN list's program
		// shallow (orSelectivities).
		return orSelectivities(parts)
	case reNot:
		return predicateSelectivity(expr.operand).Not()
	case reCompare:
		if estimatorIsNull(expr.lhs) || estimatorIsNull(expr.rhs) {
			return selectivityExpr{kind: selectivityZero}
		}
		switch expr.op {
		case opEq:
			return fractionSelectivity(selectivityEquality)
		case opNe:
			return fractionSelectivity(selectivityEquality).Not()
		default:
			return fractionSelectivity(selectivityInequality)
		}
	case reDistinct:
		s := fractionSelectivity(selectivityEquality)
		if expr.negated {
			return s
		}
		return s.Not()
	case reIsNull:
		s := fractionSelectivity(selectivityNullTest)
		if expr.negated {
			return s.Not()
		}
		return s
	case reLike, reRegex:
		// The pattern operators' class is catalog data (catalog.toml's selectivity field).
		class := likeSelectivity
		switch {
		case expr.kind == reLike && expr.insensitive:
			class = ilikeSelectivity
		case expr.kind == reRegex && expr.insensitive:
			class = iregexSelectivity
		case expr.kind == reRegex:
			class = regexSelectivity
		}
		s := estimatorSelectivityClass(class)
		if expr.negated {
			return s.Not()
		}
		return s
	case reHostFunc:
		// A host operator's declared selectivity class (HostOperator.WithSelectivity), opaque by
		// default; a host function call is opaque (builtin-registration.md §3.3 item 5).
		if expr.hostOperator != nil {
			return estimatorSelectivityClass(expr.hostOperator.selectivity.class())
		}
		return estimatorSelectivityClass(accessUnsupported)
	case reColumn:
		return fractionSelectivity(selectivityBoolean)
	case reQuantified:
		if estimatorNotAllArray(expr) {
			// `x <> ALL(array)` is the complement of `x = ANY(array)` (estimator.md §7), except that a
			// NULL array or a known NULL element proves no row true.
			if estimatorNullArray(expr.rhs) {
				return selectivityExpr{kind: selectivityZero}
			}
			elems := estimatorArrayElements(expr.rhs)
			for _, elem := range elems {
				if estimatorIsNull(elem) {
					return selectivityExpr{kind: selectivityZero}
				}
			}
			return equalityDisjunction(elems).Not()
		}
		if !estimatorAnyArray(expr) {
			return estimatorSelectivityClass(accessUnsupported)
		}
		// `x = ANY(array)` is the OR of `x = element` over its elements (estimator.md §7); a NULL
		// element contributes zero true rows.
		return equalityDisjunction(estimatorArrayElements(expr.rhs))
	case reSubquery:
		// An uncorrelated membership subquery before the uncorrelated pass marks it: values unknown.
		if queryPlanReferencesOuter(expr.subPlan, 0) {
			return estimatorSelectivityClass(accessUnsupported)
		}
		return unknownMembershipSelectivity(expr)
	case reInValues, reInitPlan:
		// A folded `x [NOT] IN (SELECT ...)` reads its value list as `= ANY` / `<> ALL` over the
		// same elements (estimator.md §7); so does a bound-capable one that already ran.
		list := membershipList{flat: expr.list}
		if expr.kind == reInitPlan {
			l, ok := expr.initInList()
			if !ok {
				// Not run yet: its values are unknown, so it reads as `= ANY` / `<> ALL` over
				// default_array_elements entries of unknown value — the point-source rule its key-set
				// access path uses (estimator.md §7).
				return unknownMembershipSelectivity(expr)
			}
			list = l
		}
		elems := make([]*rExpr, list.len())
		hasNull := false
		for i := range elems {
			v := list.at(i)
			elems[i] = valueToRExpr(v)
			hasNull = hasNull || v.kind == ValNull
		}
		if !expr.negated {
			return equalityDisjunction(elems)
		}
		if hasNull {
			return selectivityExpr{kind: selectivityZero}
		}
		return equalityDisjunction(elems).Not()
	default:
		return estimatorSelectivityClass(accessUnsupported)
	}
}

func (db *engine) predicateSelectivityWithStatistics(expr *rExpr, rel scopeRel) selectivityExpr {
	if expr == nil {
		return selectivityExpr{kind: selectivityAll}
	}
	switch expr.kind {
	case reAnd:
		var conjuncts []*rExpr
		flattenEstimatorBoolean(expr, reAnd, &conjuncts)
		if estimatorConjunctionContradictory(conjuncts) {
			return selectivityExpr{kind: selectivityZero}
		}
		used := make([]bool, len(conjuncts))
		result := selectivityExpr{kind: selectivityAll}
		for i, conjunct := range conjuncts {
			if used[i] {
				continue
			}
			paired := -1
			for j := i + 1; j < len(conjuncts); j++ {
				if !used[j] && pairedRangeConjunction(conjunct, conjuncts[j]) {
					paired = j
					break
				}
			}
			if paired >= 0 {
				used[paired] = true
				rangeEstimate, ok := db.statisticsPairedRangeSelectivity(conjunct, conjuncts[paired], rel)
				if !ok {
					rangeEstimate = fractionSelectivity(selectivityPairedRange)
				}
				result = result.And(rangeEstimate)
			} else {
				result = result.And(db.predicateSelectivityWithStatistics(conjunct, rel))
			}
		}
		return result
	case reOr, reInList:
		return db.disjunctionSelectivityWithStatistics([]*rExpr{expr}, rel)
	case reNot:
		if size, ok := db.estimateSizeFilter(expr, rel, -1); ok {
			return size.selectivity
		}
		if estimate, ok := db.statisticsNegatedLeafSelectivity(expr.operand, rel); ok {
			return estimate
		}
		return db.predicateSelectivityWithStatistics(expr.operand, rel).Not()
	default:
		if estimate, ok := db.statisticsLeafSelectivity(expr, rel); ok {
			return estimate
		}
		return predicateSelectivity(expr)
	}
}

// disjunctionSelectivityWithStatistics is the relation-aware selectivity of the OR of sources in
// order (each a reOr, a reInList, or a disjunct): the OR arm of predicateSelectivityWithStatistics,
// also used for a reInList prefix (the plan-level estimate).
func (db *engine) disjunctionSelectivityWithStatistics(sources []*rExpr, rel scopeRel) selectivityExpr {
	if estimate, ok := db.statisticsEqualityDisjunctionSelectivityOver(sources, rel); ok {
		return estimate
	}
	var disjuncts []*rExpr
	for _, source := range sources {
		flattenEstimatorBoolean(source, reOr, &disjuncts)
	}
	parts := make([]selectivityExpr, 0, len(disjuncts))
	duplicates := estimatorDuplicateEqualities(disjuncts)
	for i, disjunct := range disjuncts {
		if duplicates[i] {
			continue
		}
		parts = append(parts, db.predicateSelectivityWithStatistics(disjunct, rel))
	}
	return orSelectivities(parts)
}

// flattenEstimatorBoolean appends the operands of expr's kind-chain (reAnd or reOr) to out, in
// order; flattening an OR also takes a reInList apart into its operands (its left-deep chain's).
func flattenEstimatorBoolean(expr *rExpr, kind rExprKind, out *[]*rExpr) {
	if expr.kind == kind {
		flattenEstimatorBoolean(expr.lhs, kind, out)
		flattenEstimatorBoolean(expr.rhs, kind, out)
		return
	}
	if kind == reOr && expr.kind == reInList {
		for _, operand := range expr.sargs {
			flattenEstimatorBoolean(operand, kind, out)
		}
		return
	}
	*out = append(*out, expr)
}

// estimatorDuplicateLinearMax is the longest disjunct list estimatorDuplicateEqualities compares
// pairwise.
const estimatorDuplicateLinearMax = 32

// estimatorDuplicateKey is a literal that rexprEqShifted can find equal to another: an integer,
// boolean, text or NULL constant.
type estimatorDuplicateKey struct {
	kind rExprKind
	i    int64
	ty   scalarType // of i
	b    bool
	t    string
}

// estimatorDuplicateEqualities reports, for each disjunct, whether an earlier one is the same
// equality: both `operand = literal` (estimatorEqualityParts) with structurally equal operands and
// literals (rexprEqShifted). Only an integer, boolean, text or NULL literal is ever structurally
// equal to another, so the earlier equalities are bucketed by that literal and a disjunct is
// compared only with its bucket — the same answer as comparing it with every earlier disjunct,
// without the quadratic walk over a long IN list (cost.md §7f).
func estimatorDuplicateEqualities(disjuncts []*rExpr) []bool {
	out := make([]bool, len(disjuncts))
	// A short list compares pairwise without allocating: the buckets pay off only on a long one.
	if len(disjuncts) <= estimatorDuplicateLinearMax {
		for i, disjunct := range disjuncts {
			operand, literal, ok := estimatorEqualityParts(disjunct)
			if !ok {
				continue
			}
			for _, prior := range disjuncts[:i] {
				pOperand, pLiteral, pok := estimatorEqualityParts(prior)
				if pok && rexprEqShifted(operand, pOperand, 0) && rexprEqShifted(literal, pLiteral, 0) {
					out[i] = true
					break
				}
			}
		}
		return out
	}
	// first holds each literal's first operand (allocated at the first bucketable literal); more the
	// rare later distinct ones.
	var first map[estimatorDuplicateKey]*rExpr
	var more map[estimatorDuplicateKey][]*rExpr
	for i, disjunct := range disjuncts {
		operand, literal, ok := estimatorEqualityParts(disjunct)
		if !ok {
			continue
		}
		var key estimatorDuplicateKey
		switch literal.kind {
		case reConstInt:
			key = estimatorDuplicateKey{kind: reConstInt, i: literal.cInt, ty: literal.result}
		case reConstBool:
			key = estimatorDuplicateKey{kind: reConstBool, b: literal.cBool}
		case reConstText:
			key = estimatorDuplicateKey{kind: reConstText, t: literal.cText}
		case reConstNull:
			key = estimatorDuplicateKey{kind: reConstNull}
		default:
			continue
		}
		if first == nil {
			first = make(map[estimatorDuplicateKey]*rExpr, len(disjuncts)-i)
		}
		head, ok := first[key]
		if !ok {
			first[key] = operand
			continue
		}
		duplicate := rexprEqShifted(operand, head, 0)
		for _, prior := range more[key] {
			if duplicate {
				break
			}
			duplicate = rexprEqShifted(operand, prior, 0)
		}
		if !duplicate {
			if more == nil {
				more = map[estimatorDuplicateKey][]*rExpr{}
			}
			more[key] = append(more[key], operand)
		}
		out[i] = duplicate
	}
	return out
}

func estimatorLiteral(expr *rExpr) bool {
	switch expr.kind {
	case reConstInt, reConstBool, reConstText, reConstBpchar, reConstDecimal, reConstEnum, reConstHost,
		reConstTimestamp, reConstTimestamptz, reConstDate, reConstTime, reConstInterval, reConstFloat32,
		reConstFloat64, reConstJson, reConstJsonb, reConstJsonPath, reConstNull, reConstArray,
		reConstRange, reParam:
		return true
	default:
		return false
	}
}

// estimatorValue is a plan-time literal's constant for the estimator (estimator.md §6.1): the
// literal itself, or a parameter's bound value in a custom planning frame. nil for any other
// expression and for a parameter whose value is unavailable — a probe frame records that read, so
// the statement is planned again with its values. Every read of a literal's VALUE goes through here.
func estimatorValue(expr *rExpr) *rExpr {
	if expr == nil {
		return nil
	}
	if expr.kind == reParam {
		return expr.plan.value(expr.index)
	}
	if estimatorLiteral(expr) {
		return expr
	}
	return nil
}

// estimatorIsNull reports whether a plan-time literal is NULL. An unbound parameter is assumed
// non-NULL (estimator.md §6.1).
func estimatorIsNull(expr *rExpr) bool {
	if expr == nil {
		return false
	}
	if expr.kind == reParam {
		return expr.plan.isNull(expr.index)
	}
	return expr.kind == reConstNull
}

func estimatorEqualityParts(expr *rExpr) (*rExpr, *rExpr, bool) {
	if expr.kind != reCompare || expr.op != opEq {
		return nil, nil, false
	}
	if estimatorLiteral(expr.rhs) && !rexprIsConstant(expr.lhs) {
		return expr.lhs, expr.rhs, true
	}
	if estimatorLiteral(expr.lhs) && !rexprIsConstant(expr.rhs) {
		return expr.rhs, expr.lhs, true
	}
	return nil, nil, false
}

type estimatorComparison struct {
	operand *rExpr
	literal *rExpr
	op      binaryOp
}

func estimatorComparisonParts(expr *rExpr) (estimatorComparison, bool) {
	if expr == nil || expr.kind != reCompare || (expr.op != opEq && expr.op != opLt && expr.op != opLe && expr.op != opGt && expr.op != opGe) {
		return estimatorComparison{}, false
	}
	if estimatorLiteral(expr.rhs) && !rexprIsConstant(expr.lhs) {
		return estimatorComparison{operand: expr.lhs, literal: expr.rhs, op: expr.op}, true
	}
	if estimatorLiteral(expr.lhs) && !rexprIsConstant(expr.rhs) {
		return estimatorComparison{operand: expr.rhs, literal: expr.lhs, op: flipCompare(expr.op)}, true
	}
	return estimatorComparison{}, false
}

// estimatorLiteralCmp compares resolved, same-kind plan-time literals by the SQL comparison order.
// Unsupported/open literal kinds return false: a missed proof is a safe estimate, a false proof is not.
func estimatorLiteralCmp(a, b *rExpr) (int, bool) {
	if a = estimatorValue(a); a == nil {
		return 0, false
	}
	if b = estimatorValue(b); b == nil {
		return 0, false
	}
	if a.kind != b.kind {
		return 0, false
	}
	cmpInt := func(x, y int64) int {
		if x < y {
			return -1
		}
		if x > y {
			return 1
		}
		return 0
	}
	switch a.kind {
	case reConstInt, reConstTimestamp, reConstTimestamptz, reConstDate, reConstTime:
		return cmpInt(a.cInt, b.cInt), true
	case reConstBool:
		if a.cBool == b.cBool {
			return 0, true
		}
		if !a.cBool {
			return -1, true
		}
		return 1, true
	case reConstText:
		return strings.Compare(a.cText, b.cText), true
	case reConstHost:
		// A host constant orders by its class within its own type (layout-classes.md §13.1).
		if a.literal.hostType().name != b.literal.hostType().name {
			return 0, false
		}
		return hostCmp(a.literal, b.literal), true
	case reConstDecimal:
		return a.literal.decimal().Cmp(*b.literal.decimal()), true
	case reConstInterval:
		return a.literal.interval().spanCmp(b.literal.interval()), true
	case reConstFloat32, reConstFloat64:
		return floatTotalCmp(a.cFloat, b.cFloat), true
	default:
		return 0, false
	}
}

func estimatorComparisonSatisfied(order int, op binaryOp) bool {
	switch op {
	case opEq:
		return order == 0
	case opLt:
		return order < 0
	case opLe:
		return order <= 0
	case opGt:
		return order > 0
	case opGe:
		return order >= 0
	default:
		return true
	}
}

func estimatorComparisonsContradict(a, b estimatorComparison) bool {
	if !rexprEqShifted(a.operand, b.operand, 0) {
		return false
	}
	return estimatorBoundsContradict(a.op, a.literal, b.op, b.literal, false)
}

// estimatorBoundsContradict reports whether two comparisons against plan-time literals can never
// both hold. keySources marks scan-bound sources of a key: a bpchar constant there is the stripped
// text the key encodes (boundSource, encoding.md §2.18), so it compares as text.
func estimatorBoundsContradict(aOp binaryOp, aLiteral *rExpr, bOp binaryOp, bLiteral *rExpr, keySources bool) bool {
	// A runtime source (a sibling/outer column) cannot participate in a plan-time
	// contradiction. Check both shapes before reading either parameter value: an
	// unnecessary read would classify the whole prepared query as sensitive.
	if !estimatorLiteral(aLiteral) || !estimatorLiteral(bLiteral) {
		return false
	}
	aLiteral, bLiteral = estimatorValue(aLiteral), estimatorValue(bLiteral)
	if aLiteral == nil || bLiteral == nil {
		return false
	}
	if keySources {
		aLiteral, bLiteral = boundSource(aLiteral), boundSource(bLiteral)
	}
	// Text equality is byte identity, but range order may use a derived collation unavailable here.
	if (aLiteral.kind == reConstText || bLiteral.kind == reConstText) && (aOp != opEq || bOp != opEq) {
		return false
	}
	if aOp == opEq {
		if order, ok := estimatorLiteralCmp(aLiteral, bLiteral); ok {
			return !estimatorComparisonSatisfied(order, bOp)
		}
		return false
	}
	if bOp == opEq {
		if order, ok := estimatorLiteralCmp(bLiteral, aLiteral); ok {
			return !estimatorComparisonSatisfied(order, aOp)
		}
		return false
	}
	aLower := aOp == opGt || aOp == opGe
	bLower := bOp == opGt || bOp == opGe
	if aLower == bLower {
		return false
	}
	lowerOp, lowerLiteral, upperOp, upperLiteral := aOp, aLiteral, bOp, bLiteral
	if !aLower {
		lowerOp, lowerLiteral, upperOp, upperLiteral = bOp, bLiteral, aOp, aLiteral
	}
	order, ok := estimatorLiteralCmp(lowerLiteral, upperLiteral)
	return ok && (order > 0 || (order == 0 && (lowerOp == opGt || upperOp == opLt)))
}

func estimatorConjunctionContradictory(conjuncts []*rExpr) bool {
	comparisons := make([]estimatorComparison, 0, len(conjuncts))
	for _, conjunct := range conjuncts {
		if comparison, ok := estimatorComparisonParts(conjunct); ok {
			if estimatorIsNull(comparison.literal) {
				return true
			}
			for _, prior := range comparisons {
				if estimatorComparisonsContradict(prior, comparison) {
					return true
				}
			}
			comparisons = append(comparisons, comparison)
		}
	}
	return false
}

func normalizedRangeOperand(expr *rExpr) (*rExpr, bool, bool) {
	if expr == nil || expr.kind != reCompare || (expr.op != opGt && expr.op != opGe && expr.op != opLt && expr.op != opLe) {
		return nil, false, false
	}
	// Pair by structure alone. An endpoint like $1 + 15 need not be a literal.
	left, right := rexprIsConstant(expr.lhs), rexprIsConstant(expr.rhs)
	if left == right {
		return nil, false, false
	}
	if left {
		return expr.rhs, expr.op == opLt || expr.op == opLe, true
	}
	return expr.lhs, expr.op == opGt || expr.op == opGe, true
}

func pairedRangeConjunction(lhs, rhs *rExpr) bool {
	a, aLower, aok := normalizedRangeOperand(lhs)
	b, bLower, bok := normalizedRangeOperand(rhs)
	return aok && bok && aLower != bLower && rexprEqShifted(a, b, 0)
}

// unknownMembershipSelectivity estimates an uncorrelated `x [NOT] IN (SELECT …)` or
// `x = ANY(SELECT …)` whose values are not known yet (not run): `= ANY` / `<> ALL` over
// default_array_elements entries of unknown value — the point-source rule its key-set access path
// uses (estimator.md §7). Any other subquery form stays opaque.
func unknownMembershipSelectivity(expr *rExpr) selectivityExpr {
	membership := expr.subKind == sqIn || (expr.subKind == sqQuantified && expr.op == opEq && !expr.quantAll)
	if !membership || expr.lhs == nil || expr.rowValued {
		return estimatorSelectivityClass(accessUnsupported)
	}
	elems := make([]*rExpr, defaultArrayElements)
	for i := range elems {
		elems[i] = expr
	}
	if expr.negated {
		return equalityDisjunction(elems).Not()
	}
	return equalityDisjunction(elems)
}

func estimatorEqualitySourcesImpossible(sources []*rExpr, keyType scalarType) bool {
	for i, source := range sources {
		if estimatorIsNull(source) || (source.kind == reConstInt && keyType.IsInteger() && !keyType.InRange(source.cInt)) {
			return true
		}
		for _, prior := range sources[:i] {
			if estimatorBoundsContradict(opEq, prior, opEq, source, true) {
				return true
			}
		}
	}
	return false
}

func rangeTermsSelectivity(terms []boundTerm, keyType scalarType) selectivityExpr {
	if len(terms) == 0 {
		return selectivityExpr{kind: selectivityAll}
	}
	// Every term is checked for a NULL, an impossible equality, or a contradiction before any
	// equality decides the class, as in the Rust and TS cores.
	hasLower, hasUpper, hasEqual := false, false, false
	for i, term := range terms {
		if estimatorIsNull(term.src) {
			return selectivityExpr{kind: selectivityZero}
		}
		if term.op == opEq && term.src.kind == reConstInt && keyType.IsInteger() && !keyType.InRange(term.src.cInt) {
			return selectivityExpr{kind: selectivityZero}
		}
		for _, prior := range terms[:i] {
			if estimatorBoundsContradict(prior.op, prior.src, term.op, term.src, true) {
				return selectivityExpr{kind: selectivityZero}
			}
		}
		if term.op == opEq {
			hasEqual = true
		} else if term.op == opGt || term.op == opGe {
			hasLower = true
		} else {
			hasUpper = true
		}
	}
	if hasEqual {
		return fractionSelectivity(selectivityEquality)
	}
	if hasLower && hasUpper {
		return fractionSelectivity(selectivityPairedRange)
	}
	return fractionSelectivity(selectivityInequality)
}

func foldEqualityPrefix(count int) selectivityExpr {
	if count == 0 {
		return selectivityExpr{kind: selectivityAll}
	}
	result := fractionSelectivity(selectivityEquality)
	for i := 1; i < count; i++ {
		result = result.And(fractionSelectivity(selectivityEquality))
	}
	return result
}

// equalityDisjunction is §7.1's OR of one equality per estimator element; a NULL element
// contributes zero true rows.
func equalityDisjunction(elems []*rExpr) selectivityExpr {
	parts := make([]selectivityExpr, len(elems))
	for i, elem := range elems {
		if estimatorIsNull(elem) {
			parts[i] = selectivityExpr{kind: selectivityZero}
		} else {
			parts[i] = fractionSelectivity(selectivityEquality)
		}
	}
	return orSelectivities(parts)
}

// orSelectivities folds disjunct estimates with the OR rule as a balanced tree (the halves split
// at len/2), so an array of many elements cannot nest the program deeply. The OR rule's capped sum
// is associative, so the tree shape never changes an estimate.
func orSelectivities(parts []selectivityExpr) selectivityExpr {
	switch len(parts) {
	case 0:
		return selectivityExpr{kind: selectivityZero}
	case 1:
		return parts[0]
	}
	mid := len(parts) / 2
	return orSelectivities(parts[:mid]).Or(orSelectivities(parts[mid:]))
}

// estimatorArrayElements is the element sources of an `= ANY` array operand for the estimator
// (estimator.md §7): an ARRAY[...] constructor's element nodes; a plan-time-readable array's
// elements as literals, flattened in storage order (a NULL array has none); otherwise — a parameter
// whose value is unavailable, a correlated outer column — default_array_elements stand-ins of
// unknown value (the operand itself).
func estimatorArrayElements(array *rExpr) []*rExpr {
	switch {
	case array.kind == reArray && !array.nested:
		return array.sargs
	case array.kind == reQuantified:
		// A folded `= ANY(SELECT …)` point source: its constant array.
		return estimatorArrayElements(array.rhs)
	case array.kind == reInValues:
		// A folded `IN (SELECT …)` point source: its value list.
		elems := make([]*rExpr, len(array.list))
		for i, v := range array.list {
			elems[i] = valueToRExpr(v)
		}
		return elems
	case array.kind == reInitPlan && array.init != nil && array.init.ran:
		// A membership-subquery point source that already ran (runBoundCapableInits): its values.
		elems := make([]*rExpr, array.init.members.len())
		for i := range elems {
			elems[i] = valueToRExpr(array.init.members.at(i))
		}
		return elems
	}
	if c := estimatorValue(array); c != nil {
		switch c.kind {
		case reConstNull:
			return nil
		case reConstArray:
			values := c.literal.arrayVal().Elements
			elems := make([]*rExpr, len(values))
			for i, elem := range values {
				elems[i] = valueToRExpr(elem)
			}
			return elems
		}
	}
	elems := make([]*rExpr, defaultArrayElements)
	for i := range elems {
		elems[i] = array
	}
	return elems
}

// estimatorIntervalSpecs expands each `key = ANY(array)` disjunct into one equality disjunct per
// estimator element, in order and converted to the key's type (estimatorPointElement), so an array
// set estimates as the IN-list of its points.
func estimatorIntervalSpecs(specs []intervalSpec, keyType scalarType) []intervalSpec {
	out := specs[:0:0]
	for _, spec := range specs {
		if spec.array == nil {
			out = append(out, spec)
			continue
		}
		for _, elem := range estimatorArrayElements(spec.array) {
			terms := append([]boundTerm{{op: opEq, src: estimatorPointElement(keyType, elem)}}, spec.terms...)
			out = append(out, intervalSpec{terms: terms})
		}
	}
	return out
}

// estimatorPointElement converts a known estimator element of a `key = ANY(array)` to the key's
// type exactly as execution converts it (pointValue, estimator.md §7): an element no key value can
// equal becomes a NULL literal, contributing zero rows. An element of unknown value is unchanged.
func estimatorPointElement(keyType scalarType, elem *rExpr) *rExpr {
	c := estimatorValue(elem)
	if c == nil || c.kind == reConstNull {
		return elem
	}
	v, err := rExprConstToValue(c)
	if err != nil {
		return elem
	}
	point, ok := pointValue(keyType, v)
	if !ok {
		return &rExpr{kind: reConstNull}
	}
	if point.kind == v.kind {
		return elem
	}
	return valueToRExpr(point)
}

// estimatorAnyArray reports whether e is a `x = ANY(array)` the estimator reads as a disjunction of
// equalities: ANY (not ALL) equality over an array operand constant for the whole relation.
func estimatorAnyArray(e *rExpr) bool {
	if e.kind != reQuantified || e.op != opEq || e.quantAll || e.rowWise {
		return false
	}
	return estimatorArrayOperand(e.rhs)
}

// estimatorNotAllArray reports whether e is a `x <> ALL(array)` — the complement of `x = ANY(array)`
// — over an array operand constant for the whole relation.
func estimatorNotAllArray(e *rExpr) bool {
	if e.kind != reQuantified || e.op != opNe || !e.quantAll || e.rowWise {
		return false
	}
	return estimatorArrayOperand(e.rhs)
}

// estimatorNullArray reports an array operand the estimator reads as NULL.
func estimatorNullArray(array *rExpr) bool {
	c := estimatorValue(array)
	return c != nil && c.kind == reConstNull
}

// estimatorKnownArrayLen is the element count of a quantified comparison's array operand when the
// estimator knows it (estimator.md §8.2): an ARRAY[...] constructor's elements, or a plan-time-
// readable array's flattened elements (a NULL array has none). ok=false for any other operand.
func estimatorKnownArrayLen(array *rExpr) (int64, bool) {
	if array.kind == reArray && !array.nested {
		return int64(len(array.sargs)), true
	}
	if c := estimatorValue(array); c != nil {
		switch c.kind {
		case reConstNull:
			return 0, true
		case reConstArray:
			return int64(len(c.literal.arrayVal().Elements)), true
		}
	}
	return 0, false
}

// estimatorArrayOperand reports an array operand constant for the whole relation: a parameter, an
// array constant, a NULL, a correlated outer column, or a one-dimensional ARRAY[...] of literals,
// parameters, and outer columns.
func estimatorArrayOperand(array *rExpr) bool {
	switch array.kind {
	case reParam, reConstArray, reConstNull, reOuterColumn:
		return true
	case reArray:
		if array.nested {
			return false
		}
		for _, elem := range array.sargs {
			if !estimatorLiteral(elem) && elem.kind != reOuterColumn {
				return false
			}
		}
		return true
	}
	return false
}

func intervalSelectivity(specs []intervalSpec, clip []boundTerm, uniquePoints bool, keyType scalarType) selectivityExpr {
	var parts []selectivityExpr
	for _, spec := range estimatorIntervalSpecs(specs, keyType) {
		var s selectivityExpr
		if uniquePoints && len(spec.terms) > 0 {
			allEqual := true
			for _, term := range spec.terms {
				allEqual = allEqual && term.op == opEq
			}
			if allEqual {
				if rangeTermsSelectivity(spec.terms, keyType).kind == selectivityZero {
					s = selectivityExpr{kind: selectivityZero}
				} else {
					s = selectivityExpr{kind: selectivityUnique}
				}
			} else {
				s = rangeTermsSelectivity(spec.terms, keyType)
			}
		} else {
			s = rangeTermsSelectivity(spec.terms, keyType)
		}
		parts = append(parts, s)
	}
	disjunction := orSelectivities(parts)
	if len(clip) > 0 {
		return disjunction.And(rangeTermsSelectivity(clip, keyType))
	}
	return disjunction
}

// tupleMemberCount is a tuple-set member's estimated count (estimator.md §8.1): its structurally
// non-empty estimator disjuncts, or 1 with no set.
func tupleMemberCount(m *tupleMember) int64 {
	if m.specs == nil {
		return 1
	}
	count := int64(0)
	for _, spec := range estimatorIntervalSpecs(m.specs, m.colType) {
		if rangeTermsSelectivity(spec.terms, m.colType).kind != selectivityZero {
			count++
		}
	}
	return count
}

// tupleMemberEmpty reports a structurally empty member: an impossible equality, a contradictory
// clip, or a set with no non-empty disjunct.
func tupleMemberEmpty(m *tupleMember) bool {
	var eqs []*rExpr
	for _, t := range m.clip {
		if t.op == opEq {
			eqs = append(eqs, t.src)
		}
	}
	if estimatorEqualitySourcesImpossible(eqs, m.colType) {
		return true
	}
	if len(m.clip) > 0 && rangeTermsSelectivity(m.clip, m.colType).kind == selectivityZero {
		return true
	}
	return tupleMemberCount(m) == 0
}

// structuralTupleMemberSelectivity is one consumed member's estimate without statistics: equality
// for an equality-only member, the clipped interval-set estimate for a member with a set, and the
// clip's range estimate for a final member with no set.
func structuralTupleMemberSelectivity(m *tupleMember) selectivityExpr {
	switch {
	case m.specs != nil:
		return intervalSelectivity(m.specs, m.clip, false, m.colType)
	case m.point:
		return fractionSelectivity(selectivityEquality)
	default:
		return rangeTermsSelectivity(m.clip, m.colType)
	}
}

// statisticsTupleMemberSelectivity refines structuralTupleMemberSelectivity by the member column's
// statistics, as a single-key bound is.
func (db *engine) statisticsTupleMemberSelectivity(m *tupleMember, rel scopeRel) selectivityExpr {
	switch {
	case m.specs != nil:
		return db.intervalSelectivityWithStatistics(m.specs, m.clip, false, m.colType, m.column, rel)
	case m.point:
		for _, t := range m.clip {
			if t.op == opEq {
				if refined, ok := db.statisticsBoundSourceSelectivity(rel, m.column, opEq, t.src, true); ok {
					return refined
				}
				break
			}
		}
		return fractionSelectivity(selectivityEquality)
	default:
		if refined, ok := db.statisticsBoundTermsSelectivity(rel, m.column, m.clip); ok {
			return refined
		}
		return rangeTermsSelectivity(m.clip, m.colType)
	}
}

// tupleSetSelectivity estimates a composite-PK or index tuple set (estimator.md §8.1): the
// execution's member walk over estimated counts; zero if a consumed member is empty; otherwise the
// AND of member estimates in key order, then — when the key is unique and every one of its
// memberCount members is consumed as a point — the OR of K full-key equalities over that, so the
// rows are min(AND, K).
func tupleSetSelectivity(tuple []tupleMember, memberCount int, unique bool, member func(*tupleMember) selectivityExpr) selectivityExpr {
	product := int64(1)
	consumed, allPoints := 0, true
	for i := range tuple {
		m := &tuple[i]
		if tupleMemberEmpty(m) {
			return selectivityExpr{kind: selectivityZero}
		}
		count := tupleMemberCount(m)
		if i > 0 && count > 1 && satEstimateMul(product, count) > maxKeySetProbes {
			break
		}
		product = satEstimateMul(product, count)
		consumed++
		allPoints = allPoints && m.point
	}
	result := member(&tuple[0])
	for i := 1; i < consumed; i++ {
		result = result.And(member(&tuple[i]))
	}
	if unique && allPoints && consumed == memberCount {
		parts := make([]selectivityExpr, product)
		for i := range parts {
			parts[i] = selectivityExpr{kind: selectivityUnique}
		}
		result = result.And(orSelectivities(parts))
	}
	return result
}

// readableKeySetPoints counts a PK interval set's point intervals as execution builds them
// (estimator.md §8.1): when every source of the set is plan-time readable, its canonical intervals
// are built exactly as execution builds them — deduplicated, clipped, and adjacent fixed-width
// points merged into ranges — and each remaining whole-key point is one descent. ok is false when
// any source is unreadable (a correlated column, an unbound parameter, an unfolded subquery).
func readableKeySetPoints(ks *pkKeySetPlan) (int64, bool) {
	intervals, ok := readableKeySetIntervals(ks)
	if !ok {
		return 0, false
	}
	count := int64(0)
	for _, b := range intervals {
		if b.isPoint() {
			count++
		}
	}
	return count, true
}

// readableKeySetIntervals is a PK interval set's canonical intervals built at plan time, exactly as
// execution builds them, when every source of the set is readable (estimatorSourceReadable).
func readableKeySetIntervals(ks *pkKeySetPlan) ([]keyBound, bool) {
	var frame *planFrame
	readable := func(terms []boundTerm, specs []intervalSpec) bool {
		for _, t := range terms {
			if !estimatorSourceReadable(t.src, &frame) {
				return false
			}
		}
		for _, spec := range specs {
			for _, t := range spec.terms {
				if !estimatorSourceReadable(t.src, &frame) {
					return false
				}
			}
			if spec.array != nil && !estimatorSourceReadable(spec.array, &frame) {
				return false
			}
		}
		return true
	}
	if !readable(ks.clip, ks.specs) {
		return nil, false
	}
	for i := range ks.tuple {
		if !readable(ks.tuple[i].clip, ks.tuple[i].specs) {
			return nil, false
		}
	}
	var params []Value
	if frame != nil {
		params = frame.values
	}
	return ks.intervals(params, nil, nil), true
}

// estimatorSourceReadable reports whether a key-set source's value is known at plan time: a literal,
// a parameter whose bound value a custom frame supplies (recorded in *frame), a folded membership
// subquery's values, or an ARRAY[…] of readable elements.
func estimatorSourceReadable(src *rExpr, frame **planFrame) bool {
	switch src.kind {
	case reParam:
		if src.plan.value(src.index) == nil {
			return false
		}
		*frame = src.plan
		return true
	case reQuantified:
		return estimatorSourceReadable(src.rhs, frame)
	case reInValues:
		return true
	case reInitPlan:
		return src.init != nil && src.init.ran
	case reArray:
		if src.nested {
			return false
		}
		for _, elem := range src.sargs {
			if !estimatorSourceReadable(elem, frame) {
				return false
			}
		}
		return true
	}
	return estimatorLiteral(src)
}

// pkPointProbes is a PK candidate's estimated point descents (cost.md §3 "index_fetch", estimator.md
// §8.1). None when the table's root is its only leaf. Otherwise 1 for a whole-key equality bound;
// for an interval set whose sources are all readable, its point intervals as execution builds them;
// else its structurally non-empty pure-equality disjuncts (a single-column key) or, for a composite
// tuple set consuming every member as a point member, the product of the member counts. Any other
// candidate makes none.
func pkPointProbes(candidate scanCandidate, tableHeight int64) int64 {
	// A descent into a tree whose root is its only leaf charges no index_fetch (cost.md §3).
	if tableHeight < 2 {
		return 0
	}
	if candidate.identity.kind == scanCandidatePKInterval && candidate.bound != nil && candidate.bound.pkSet != nil {
		if count, ok := readableKeySetPoints(candidate.bound.pkSet); ok {
			return count
		}
	}
	switch {
	case candidate.identity.kind == scanCandidatePK && candidate.bound != nil && candidate.bound.pk != nil:
		bound := candidate.bound.pk
		if len(bound.eqCols) != bound.memberCount || len(bound.rangeTerms) != 0 {
			return 0
		}
		for _, eqCol := range bound.eqCols {
			if estimatorEqualitySourcesImpossible(eqCol.srcs, eqCol.colType) {
				return 0
			}
		}
		return 1
	case candidate.identity.kind == scanCandidatePKInterval && candidate.bound != nil && candidate.bound.pkSet != nil:
		ks := candidate.bound.pkSet
		if ks.tuple == nil {
			count := int64(0)
			for _, spec := range estimatorIntervalSpecs(ks.specs, ks.pkType) {
				if len(spec.terms) == 0 {
					continue
				}
				allEq := true
				for _, t := range spec.terms {
					allEq = allEq && t.op == opEq
				}
				if allEq && rangeTermsSelectivity(spec.terms, ks.pkType).kind != selectivityZero {
					count++
				}
			}
			return count
		}
		product := int64(1)
		consumed := 0
		for i := range ks.tuple {
			m := &ks.tuple[i]
			if tupleMemberEmpty(m) {
				return 0
			}
			count := tupleMemberCount(m)
			if i > 0 && count > 1 && satEstimateMul(product, count) > maxKeySetProbes {
				break
			}
			if !m.point {
				return 0
			}
			product = satEstimateMul(product, count)
			consumed++
		}
		if consumed == ks.memberCount {
			return product
		}
		return 0
	}
	return 0
}

func candidateAccessSelectivity(candidate scanCandidate, rel scopeRel) selectivityExpr {
	switch candidate.identity.kind {
	case scanCandidatePK:
		bound := candidate.bound.pk
		for _, eqCol := range bound.eqCols {
			if estimatorEqualitySourcesImpossible(eqCol.srcs, eqCol.colType) {
				return selectivityExpr{kind: selectivityZero}
			}
		}
		if len(bound.eqCols) == bound.memberCount && len(bound.rangeTerms) == 0 {
			return selectivityExpr{kind: selectivityUnique}
		}
		result := foldEqualityPrefix(len(bound.eqCols))
		if len(bound.rangeTerms) > 0 {
			result = result.And(rangeTermsSelectivity(bound.rangeTerms, bound.rangeType))
		}
		return result
	case scanCandidateBtree:
		bound := candidate.bound.index
		for _, eqCol := range bound.eqCols {
			if estimatorEqualitySourcesImpossible(eqCol.srcs, eqCol.colType) {
				return selectivityExpr{kind: selectivityZero}
			}
		}
		unique := false
		for _, idx := range rel.table.Indexes {
			if idx.Name == candidate.identity.indexName {
				unique = idx.Unique && len(bound.eqCols) == len(idx.Keys) && len(bound.rangeTerms) == 0
				break
			}
		}
		if unique {
			return selectivityExpr{kind: selectivityUnique}
		}
		result := foldEqualityPrefix(len(bound.eqCols))
		if len(bound.rangeTerms) > 0 {
			result = result.And(rangeTermsSelectivity(bound.rangeTerms, bound.rangeType))
		}
		return result
	case scanCandidateGist:
		return candidate.bound.gist.structuralSelectivity()
	case scanCandidateGin:
		return candidate.bound.gin.structuralSelectivity()
	case scanCandidatePKInterval:
		if candidate.bound.pkSet.tuple != nil {
			ks := candidate.bound.pkSet
			return tupleSetSelectivity(ks.tuple, ks.memberCount, true, structuralTupleMemberSelectivity)
		}
		return intervalSelectivity(candidate.bound.pkSet.specs, candidate.bound.pkSet.clip, true, candidate.bound.pkSet.pkType)
	case scanCandidateIndexInterval:
		unique := false
		for _, idx := range rel.table.Indexes {
			if idx.Name == candidate.identity.indexName {
				unique = idx.Unique
				break
			}
		}
		ks := candidate.bound.indexSet
		if len(ks.tuple) > 1 {
			return tupleSetSelectivity(ks.tuple, len(ks.slots), unique, structuralTupleMemberSelectivity)
		}
		lead := ks.tuple[0]
		return intervalSelectivity(lead.specs, lead.clip, unique && len(ks.slots) == 1, lead.colType)
	default:
		return selectivityExpr{kind: selectivityAll}
	}
}

func (db *engine) intervalSelectivityWithStatistics(
	specs []intervalSpec,
	clip []boundTerm,
	uniquePoints bool,
	keyType scalarType,
	column int,
	rel scopeRel,
) selectivityExpr {
	var parts []selectivityExpr
	for _, spec := range estimatorIntervalSpecs(specs, keyType) {
		structural := rangeTermsSelectivity(spec.terms, keyType)
		term := structural
		allEqual := len(spec.terms) > 0
		for _, bound := range spec.terms {
			allEqual = allEqual && bound.op == opEq
		}
		if structural.kind != selectivityZero && uniquePoints && allEqual {
			term = selectivityExpr{kind: selectivityUnique}
		} else if structural.kind != selectivityZero {
			if estimated, ok := db.statisticsBoundTermsSelectivity(rel, column, spec.terms); ok {
				term = estimated
			}
		}
		parts = append(parts, term)
	}
	disjunction := orSelectivities(parts)
	if len(clip) > 0 {
		clipEstimate := rangeTermsSelectivity(clip, keyType)
		if estimated, ok := db.statisticsBoundTermsSelectivity(rel, column, clip); ok {
			clipEstimate = estimated
		}
		return disjunction.And(clipEstimate)
	}
	return disjunction
}

func (db *engine) candidateAccessSelectivityWithStatistics(candidate scanCandidate, rel scopeRel, structural selectivityExpr) selectivityExpr {
	access := db.accessSelectivityWithStatistics(candidate, rel, structural)
	return db.partialIndexScanSelectivity(access, candidate, rel)
}

// partialIndexScanSelectivity narrows a candidate's access selectivity by a PARTIAL index's predicate:
// the index holds only its qualifying rows (indexes.md §9), so its scan rows are the access
// predicate's rows further narrowed by the index predicate (estimator.md §7). Each top-level
// predicate conjunct that reads no column of a key element the access predicate constrains applies
// its selectivity, in predicate order — refined by the table's column statistics where they apply,
// else structural, exactly as a WHERE leaf is (statistics.md §6). A conjunct over a constrained
// column is skipped, since it usually restates the access predicate's own range.
func (db *engine) partialIndexScanSelectivity(access selectivityExpr, candidate scanCandidate, rel scopeRel) selectivityExpr {
	if access.kind == selectivityZero || access.kind == selectivityUnique {
		return access
	}
	if candidate.bound == nil {
		return access
	}
	var constrained int
	switch {
	case candidate.bound.index != nil:
		constrained = len(candidate.bound.index.eqCols)
		if candidate.bound.index.rangeTerms != nil {
			constrained++
		}
	case candidate.bound.indexSet != nil:
		constrained = len(candidate.bound.indexSet.tuple)
	case candidate.bound.gist != nil:
		// A GiST bound constrains every one of its key columns (gist.md §5.1/§5.2).
		constrained = len(candidate.bound.gist.comps)
	default:
		return access
	}
	var idx *indexDef
	for i := range rel.table.Indexes {
		if rel.table.Indexes[i].Name == candidate.identity.indexName {
			idx = &rel.table.Indexes[i]
			break
		}
	}
	if idx == nil || idx.Predicate == nil {
		return access
	}
	rindex, err := db.resolveIndex(rel.table, *idx)
	if err != nil || rindex.Predicate == nil {
		return access
	}
	read := make([]bool, len(rel.table.Columns))
	for i, key := range rindex.Keys {
		if i >= constrained {
			break
		}
		if key.Expr == nil {
			read[key.Col] = true
		} else {
			collectTouched(key.Expr, 0, read)
		}
	}
	var conjuncts []*rExpr
	flattenEstimatorBoolean(rindex.Predicate, reAnd, &conjuncts)
	// The predicate reads the table's own columns (offset 0), wherever the relation sits in a join.
	tableRel := rel
	tableRel.offset = 0
	result := access
	for _, conjunct := range conjuncts {
		touched := make([]bool, len(rel.table.Columns))
		collectTouched(conjunct, 0, touched)
		overlaps := false
		for i := range touched {
			if touched[i] && read[i] {
				overlaps = true
				break
			}
		}
		if overlaps {
			continue
		}
		result = result.And(db.predicateSelectivityWithStatistics(conjunct, tableRel))
	}
	return result
}

func (db *engine) accessSelectivityWithStatistics(candidate scanCandidate, rel scopeRel, structural selectivityExpr) selectivityExpr {
	if structural.kind == selectivityZero || structural.kind == selectivityUnique {
		return structural
	}
	switch candidate.identity.kind {
	case scanCandidatePK:
		result := selectivityExpr{kind: selectivityAll}
		for _, eq := range candidate.bound.pk.eqCols {
			column := rel.table.ColumnIndex(eq.name)
			estimate := fractionSelectivity(selectivityEquality)
			if column >= 0 && len(eq.srcs) > 0 {
				if refined, ok := db.statisticsBoundSourceSelectivity(rel, column, opEq, eq.srcs[0], true); ok {
					estimate = refined
				}
			}
			result = result.And(estimate)
		}
		if len(candidate.bound.pk.rangeTerms) > 0 {
			column := rel.table.ColumnIndex(candidate.bound.pk.rangeName)
			estimate := rangeTermsSelectivity(candidate.bound.pk.rangeTerms, candidate.bound.pk.rangeType)
			if column >= 0 {
				if refined, ok := db.statisticsBoundTermsSelectivity(rel, column, candidate.bound.pk.rangeTerms); ok {
					estimate = refined
				}
			}
			result = result.And(estimate)
		}
		return result
	case scanCandidateBtree:
		var index *indexDef
		for i := range rel.table.Indexes {
			if rel.table.Indexes[i].Name == candidate.identity.indexName {
				index = &rel.table.Indexes[i]
				break
			}
		}
		if index == nil {
			return structural
		}
		result := selectivityExpr{kind: selectivityAll}
		for position, eq := range candidate.bound.index.eqCols {
			estimate := fractionSelectivity(selectivityEquality)
			if position < len(index.Keys) {
				if column, ok := index.Keys[position].asColumn(); ok && len(eq.srcs) > 0 {
					if refined, ok := db.statisticsBoundSourceSelectivity(rel, column, opEq, eq.srcs[0], true); ok {
						estimate = refined
					}
				}
			}
			result = result.And(estimate)
		}
		if len(candidate.bound.index.rangeTerms) > 0 {
			estimate := rangeTermsSelectivity(candidate.bound.index.rangeTerms, candidate.bound.index.rangeType)
			position := len(candidate.bound.index.eqCols)
			if position < len(index.Keys) {
				if column, ok := index.Keys[position].asColumn(); ok {
					if refined, ok := db.statisticsBoundTermsSelectivity(rel, column, candidate.bound.index.rangeTerms); ok {
						estimate = refined
					}
				}
			}
			result = result.And(estimate)
		}
		return result
	case scanCandidatePKInterval:
		if candidate.bound.pkSet.tuple != nil {
			ks := candidate.bound.pkSet
			return tupleSetSelectivity(ks.tuple, ks.memberCount, true, func(m *tupleMember) selectivityExpr {
				return db.statisticsTupleMemberSelectivity(m, rel)
			})
		}
		if len(rel.table.PK) != 1 {
			return structural
		}
		bound := candidate.bound.pkSet
		return db.intervalSelectivityWithStatistics(bound.specs, bound.clip, true, bound.pkType, rel.table.PK[0], rel)
	case scanCandidateIndexInterval:
		var index *indexDef
		for i := range rel.table.Indexes {
			if rel.table.Indexes[i].Name == candidate.identity.indexName {
				index = &rel.table.Indexes[i]
				break
			}
		}
		if index == nil || len(index.Keys) == 0 {
			return structural
		}
		column, ok := index.Keys[0].asColumn()
		if !ok {
			return structural
		}
		bound := candidate.bound.indexSet
		if len(bound.tuple) > 1 {
			return tupleSetSelectivity(bound.tuple, len(bound.slots), index.Unique, func(m *tupleMember) selectivityExpr {
				return db.statisticsTupleMemberSelectivity(m, rel)
			})
		}
		lead := bound.tuple[0]
		return db.intervalSelectivityWithStatistics(lead.specs, lead.clip, index.Unique && len(index.Keys) == 1, lead.colType, column, rel)
	default:
		return structural
	}
}

func estimatorOperatorNodes(expr *rExpr) int64 {
	if expr == nil {
		return 0
	}
	switch expr.kind {
	case reColumn, reOuterColumn, reParam, reConstInt, reConstBool, reConstText, reConstDecimal,
		reConstTimestamp, reConstTimestamptz, reConstDate, reConstTime,
		reConstInterval, reConstFloat32, reConstFloat64, reConstJson, reConstJsonb,
		reConstJsonPath, reConstNull, reConstArray, reConstRange, reDateClock, reConstEnum, reConstHost, reConstBpchar:
		return 0
	}
	total := int64(1)
	// A quantified comparison charges one operator_eval per element it compares, and a folded IN
	// list one per value (cost.md §3); the estimator counts them when the elements are known.
	switch expr.kind {
	case reHostFunc:
		// A host call charges its declared cost in place of one operator_eval (cost.md §6 design (a)),
		// so the estimate counts that, as the runtime meter does (estimator.md §2,
		// builtin-registration.md §3.3 item 5).
		total = expr.hostCost
	case reQuantified:
		if n, ok := estimatorKnownArrayLen(expr.rhs); ok {
			total = satEstimateAdd(total, n)
		}
	case reInValues:
		total = satEstimateAdd(total, int64(len(expr.list)))
	case reInitPlan:
		// An IN subquery that already ran counts as its folded list (one per value).
		if l, ok := expr.initInList(); ok {
			total = satEstimateAdd(total, int64(l.len()))
		}
	case reInList:
		// The chain's n − 1 OR nodes (this one is counted above); its operands are summed below.
		total = satEstimateAdd(total, int64(len(expr.sargs))-2)
	}
	if (expr.kind == reAnd || expr.kind == reOr) && expr.lhs.kind == expr.kind {
		// A left-deep AND / OR chain (an IN list's desugar, grammar.md §20) is summed along its
		// left spine iteratively, not by recursing into each lhs, so the stack does not grow with
		// the chain (cost.md §7f); the saturating sum is the same.
		total = satEstimateAdd(total, estimatorOperatorNodes(expr.rhs))
		spine := expr.lhs
		for spine.kind == expr.kind {
			total = satEstimateAdd(total, satEstimateAdd(1, estimatorOperatorNodes(spine.rhs)))
			spine = spine.lhs
		}
		return satEstimateAdd(total, estimatorOperatorNodes(spine))
	}
	for c := range expr.children {
		total = satEstimateAdd(total, estimatorOperatorNodes(c))
	}
	return total
}

func clampEstimatedPages(rows, nodes, height int64) int64 {
	if rows == 0 || nodes == 0 {
		return 0
	}
	pages := rows
	if pages < height {
		pages = height
	}
	if pages > nodes {
		pages = nodes
	}
	return pages
}

// candidateProvablyEmpty reports that a candidate's access predicate selects no row before any
// statistic (estimator.md §9.1): its structural selectivity is zero (a contradiction, a NULL or
// out-of-range equality), or it is a PK interval set whose readable sources build no interval. Such a
// candidate reads nothing at run time.
func candidateProvablyEmpty(candidate scanCandidate, structural selectivityExpr) bool {
	if candidate.identity.kind == scanCandidateFull {
		return false
	}
	if candidate.identity.kind == scanCandidatePKInterval && candidate.bound != nil && candidate.bound.pkSet != nil {
		if intervals, ok := readableKeySetIntervals(candidate.bound.pkSet); ok && len(intervals) == 0 {
			return true
		}
	}
	return structural.kind == selectivityZero
}

// The inventory lives for one search. A trial may reuse access work and
// the unmodified WHERE selectivity. Each has a different population.
type scanInventory struct {
	candidates  []scanCandidate
	estimates   []candidateEstimate
	population  int64
	filter      *rExpr
	selectivity selectivityExpr
	filterNodes int64
}

func (db *engine) estimateScanCandidates(candidates []scanCandidate, rel scopeRel, producesRows bool) []candidateEstimate {
	return db.estimateScanInventory(candidates, rel, producesRows).estimates
}

func (db *engine) estimateScanInventory(candidates []scanCandidate, rel scopeRel, producesRows bool) scanInventory {
	snap := db.relationSnap(rel.db, rel.table.Name)
	store := snap.store(rel.table.Name)
	if store == nil || len(candidates) == 0 {
		return scanInventory{candidates: candidates}
	}
	rowCount, known := store.Count()
	if !known {
		rowCount = 0
	}
	out := make([]candidateEstimate, len(candidates))
	selectivities := make([]selectivityExpr, len(candidates))
	accessProvesEmpty := false
	for i, candidate := range candidates {
		structural := candidateAccessSelectivity(candidate, rel)
		selectivities[i] = db.candidateAccessSelectivityWithStatistics(candidate, rel, structural)
		out[i].empty = candidateProvablyEmpty(candidate, structural)
		accessProvesEmpty = accessProvesEmpty || selectivities[i].kind == selectivityZero
	}
	filter := candidates[0].residual
	selectivity := db.predicateSelectivityWithStatistics(filter, rel)
	// An empty access overrides the inventory's output only. The logical
	// Filter in a competing pipeline still estimates the complete predicate.
	outputRows := int64(0)
	if !accessProvesEmpty {
		outputRows = estimateSelectivity(selectivity, rowCount)
	}
	tableHeight := int64(store.Height())
	filterNodes := estimatorOperatorNodes(filter)
	for i, candidate := range candidates {
		kind := estimatorAccessPathOrder[int(candidate.identity.kind)]
		selectivity := selectivities[i]
		scanRows := estimateSelectivity(selectivity, rowCount)
		accessNodes, accessHeight := int64(store.NodeCount()), tableHeight
		if candidate.identity.kind == scanCandidateBtree || candidate.identity.kind == scanCandidateIndexInterval {
			if indexStore := snap.indexStore(candidate.identity.indexName); indexStore != nil {
				accessNodes, accessHeight = int64(indexStore.NodeCount()), int64(indexStore.Height())
			}
		}
		accessPages := accessNodes
		if candidate.identity.kind == scanCandidateGin && candidate.bound != nil && candidate.bound.gin != nil {
			accessPages = db.ginStructuralPages(candidate.bound.gin, selectivity, rel, accessNodes, accessHeight)
		} else if candidate.identity.kind != scanCandidateFull {
			pageRows := estimateSelectivity(selectivity, accessNodes)
			accessPages = clampEstimatedPages(pageRows, accessNodes, accessHeight)
		}
		if candidate.bound != nil && candidate.bound.index != nil && candidate.bound.index.endpoint != nil {
			scanRows, accessPages = min64(scanRows, 1), accessHeight
		}
		accessWork := int64(0)
		if candidate.identity.kind == scanCandidateGin {
			accessWork = scanRows
		} else if candidate.identity.kind == scanCandidateGist {
			accessWork = min(rowCount, clampEstimate(accessPages*defaultGistNodeEntries))
		}
		if estimate, ok := db.ginCandidateTermEstimate(candidate.bound, candidate.residual, rel); ok {
			scanRows, accessWork, accessPages = estimate.rows, estimate.entries, estimate.pages
		}
		estimate := estimateCandidate(candidateEstimateInputs{
			kind: kind, indexName: candidate.identity.indexName, scanRows: scanRows,
			outputRows: outputRows, accessPages: accessPages, tableHeight: tableHeight,
			filterNodes: filterNodes, accessWork: accessWork, pointProbes: pkPointProbes(candidate, tableHeight),
			producesRows: producesRows,
		})
		estimate.empty = out[i].empty
		out[i] = estimate
	}
	return scanInventory{
		candidates: candidates, estimates: out, population: rowCount,
		filter: filter, selectivity: selectivity, filterNodes: filterNodes,
	}
}

// structuralSelectivity is a GIN bound's structural access selectivity (estimator.md §7): its
// strategy's access-method class, or for a disjunctive bound the OR fold of every arm's class in
// source order.
func (gb *ginBoundPlan) structuralSelectivity() selectivityExpr {
	if len(gb.andCols) > 0 {
		// A combined multi-column bound: the AND fold of its columns' classes in key order.
		sel := gb.andCols[0].strategy.accessSelectivity()
		for _, col := range gb.andCols[1:] {
			sel = sel.And(col.strategy.accessSelectivity())
		}
		return sel
	}
	if len(gb.orArms) == 0 {
		return gb.strategy.accessSelectivity()
	}
	parts := make([]selectivityExpr, len(gb.orArms))
	for i, arm := range gb.orArms {
		parts[i] = arm.strategy.accessSelectivity()
	}
	return orSelectivities(parts)
}

// accessSelectivity is the strategy's access-method class (spec/cost/estimator.toml).
func (s ginStrategy) accessSelectivity() selectivityExpr {
	switch s {
	case ginContains:
		return estimatorSelectivityClass(accessGinContains)
	case ginContainedBy:
		return estimatorSelectivityClass(accessGinContained)
	case ginOverlaps:
		return estimatorSelectivityClass(accessGinOverlaps)
	case ginMember:
		return estimatorSelectivityClass(accessGinMember)
	case ginJsonbContains:
		return estimatorSelectivityClass(accessGinJsonbContains)
	case ginJsonbExists:
		return estimatorSelectivityClass(accessGinJsonbExists)
	case ginJsonbExistsAny:
		return estimatorSelectivityClass(accessGinJsonbExistsAny)
	case ginJsonbExistsAll:
		return estimatorSelectivityClass(accessGinJsonbExistsAll)
	case ginJsonPathExists:
		return estimatorSelectivityClass(accessGinJsonbPathExists)
	case ginJsonPathMatch:
		return estimatorSelectivityClass(accessGinJsonbPathMatch)
	default:
		return estimatorSelectivityClass(accessGinEqual)
	}
}

// ginCandidateTermOverride is a GIN candidate's scan rows, gin_entry work, and index pages from its
// column's term statistics (statistics.md §6.1).
type ginCandidateTermOverride struct {
	rows, entries, pages int64
}

// ginCandidateTermEstimate prices a GIN candidate from its column's term statistics, or ok=false when
// the access-method default applies.
func (db *engine) ginCandidateTermEstimate(bound *scanBound, residual *rExpr, rel scopeRel) (ginCandidateTermOverride, bool) {
	if bound == nil || bound.gin == nil || residual == nil {
		return ginCandidateTermOverride{}, false
	}
	gb := bound.gin
	if len(gb.andCols) > 0 {
		return db.ginCombinedTermEstimate(gb, residual, rel)
	}
	type armOperand struct {
		arm     ginArm
		operand *rExpr
	}
	var arms []armOperand
	if len(gb.orArms) == 0 {
		// A single-conjunct bound is one arm on its own index and column.
		strategy, operand, ok := ginMatch(residual, gb.colGlobal, gb.opclass())
		if !ok || strategy != gb.strategy {
			return ginCandidateTermOverride{}, false
		}
		arms = append(arms, armOperand{gb.singleArm(), operand})
	} else {
		// A disjunctive bound (gin.md §6.3) prices every arm on its own column and sums them (the
		// OR rule's disjoint-union upper estimate, estimator.md §7.1); any arm without a term
		// estimate keeps the structural default for the whole bound.
		or := ginOrMatchArms(residual, gb.orArms)
		if or == nil {
			return ginCandidateTermOverride{}, false
		}
		for i, d := range ginOrArms(or) {
			arm := gb.orArms[i]
			_, operand, ok := ginMatch(d, arm.colGlobal, arm.opclass)
			if !ok {
				return ginCandidateTermOverride{}, false
			}
			arms = append(arms, armOperand{arm, operand})
		}
	}
	// Per distinct index, in first-arm order: its arms' summed entries and its total occurrences.
	type indexEntries struct {
		name           string
		entries, total int64
	}
	var perIndex []indexEntries
	var columns []int
	var rows int64
	for _, ao := range arms {
		arm := ao.arm
		if arm.colGlobal < rel.offset {
			return ginCandidateTermOverride{}, false
		}
		column := arm.colGlobal - rel.offset
		e := db.statisticsGinEstimate(rel, column, arm.opclass, arm.strategy, ao.operand)
		if e == nil {
			return ginCandidateTermOverride{}, false
		}
		rows = satEstimateAdd(rows, e.rows)
		if !slices.Contains(columns, column) {
			columns = append(columns, column)
		}
		found := false
		for k := range perIndex {
			if perIndex[k].name == arm.nameKey {
				perIndex[k].entries = satEstimateAdd(perIndex[k].entries, e.entries)
				found = true
				break
			}
		}
		if found {
			continue
		}
		// A multi-column index's entries span every key column (gin.md §4.4): its total is the sum
		// of each column's term occurrences (a column without term facts contributes none).
		total := e.totalEntries
		if arm.tagged {
			for _, idx := range rel.table.Indexes {
				if idx.Name != arm.nameKey {
					continue
				}
				total = 0
				for _, c := range idx.columnOrdinals() {
					if t, ok := db.statisticsGinTotalEntries(rel, c); ok {
						total = satEstimateAdd(total, t)
					}
				}
				break
			}
		}
		perIndex = append(perIndex, indexEntries{name: arm.nameKey, entries: e.entries, total: total})
	}
	if len(gb.orArms) > 0 {
		// The union holds at most every non-NULL row of the arms' columns, and the table's rows.
		var limit int64
		for _, column := range columns {
			current := db.currentColumnStatistics(rel, column)
			if current == nil {
				return ginCandidateTermOverride{}, false
			}
			limit = satEstimateAdd(limit, current.nonnullRows)
		}
		if len(columns) > 1 {
			var tableRows int64
			if store := db.lkpStoreScoped(rel.db, rel.table.Name); store != nil {
				if n, known := store.Count(); known {
					tableRows = n
				}
			}
			limit = min64(limit, tableRows)
		}
		rows = min64(rows, limit)
	}
	var entries, pages int64
	for _, ie := range perIndex {
		entries = satEstimateAdd(entries, ie.entries)
		index := db.relationSnap(rel.db, rel.table.Name).indexStore(ie.name)
		if index == nil {
			return ginCandidateTermOverride{}, false
		}
		nodes, height := int64(index.NodeCount()), int64(index.Height())
		pages = satEstimateAdd(pages, clampEstimatedPages(statisticsScale(nodes, ie.entries, max64(1, ie.total)), nodes, height))
	}
	return ginCandidateTermOverride{rows: rows, entries: entries, pages: pages}, true
}

// ginCombinedTermEstimate is a combined multi-column bound's term estimate (gin.md §4.4,
// statistics.md §6.1): its key columns' estimates folded in key order like a term tree's AND node —
// the first column's rows and entries, then each later column adds its entries and scales the rows by
// its rows / N — or ok=false when any column has no term estimate. Pages scale the summed entries
// over the index's total occurrences.
func (db *engine) ginCombinedTermEstimate(gb *ginBoundPlan, filter *rExpr, rel scopeRel) (ginCandidateTermOverride, bool) {
	var rows, entries int64
	for i, col := range gb.andCols {
		strategy, operand, ok := ginMatch(filter, col.colGlobal, col.opclass)
		if !ok || strategy != col.strategy || col.colGlobal < rel.offset {
			return ginCandidateTermOverride{}, false
		}
		column := col.colGlobal - rel.offset
		e := db.statisticsGinEstimate(rel, column, col.opclass, strategy, operand)
		if e == nil {
			return ginCandidateTermOverride{}, false
		}
		current := db.currentColumnStatistics(rel, column)
		if current == nil {
			return ginCandidateTermOverride{}, false
		}
		if i == 0 {
			rows, entries = e.rows, e.entries
		} else {
			rows = statisticsScale(rows, e.rows, current.rows)
			entries = satEstimateAdd(entries, e.entries)
		}
	}
	var total int64
	for _, idx := range rel.table.Indexes {
		if idx.Name != gb.nameKey {
			continue
		}
		for _, c := range idx.columnOrdinals() {
			if t, ok := db.statisticsGinTotalEntries(rel, c); ok {
				total = satEstimateAdd(total, t)
			}
		}
		break
	}
	index := db.relationSnap(rel.db, rel.table.Name).indexStore(gb.nameKey)
	if index == nil {
		return ginCandidateTermOverride{}, false
	}
	nodes, height := int64(index.NodeCount()), int64(index.Height())
	pages := clampEstimatedPages(statisticsScale(nodes, entries, max64(1, total)), nodes, height)
	return ginCandidateTermOverride{rows: rows, entries: entries, pages: pages}, true
}

// ginStructuralPages is a GIN bound's structural index pages (gin.md §6.3, estimator.md §8.1): for
// each distinct index it reads, in first-arm order, selectivity applied to that index's node count
// and clamped to [height, node_count], summed with saturation. A missing index store falls back to
// the table's dimensions.
func (db *engine) ginStructuralPages(gb *ginBoundPlan, selectivity selectivityExpr, rel scopeRel, tableNodes, tableHeight int64) int64 {
	var pages int64
	for _, name := range gb.indexNames() {
		nodes, height := tableNodes, tableHeight
		if index := db.relationSnap(rel.db, rel.table.Name).indexStore(name); index != nil {
			nodes, height = int64(index.NodeCount()), int64(index.Height())
		}
		pages = satEstimateAdd(pages, clampEstimatedPages(estimateSelectivity(selectivity, nodes), nodes, height))
	}
	return pages
}

// --- P5 whole-plan propagation ---------------------------------------------------------------

type estimateCTECtx struct {
	// Earlier bindings lack final modes during selection. Their rows live on planRel.
	base   int
	modes  []cteMode
	bodies []estimatedPlan
}

func sumExprNodes(exprs []*rExpr) int64 {
	var total int64
	for _, expr := range exprs {
		total = satEstimateAdd(total, estimatorOperatorNodes(expr))
	}
	return total
}

func addPlanEstimateUnits(dst *planEstimate, src planEstimate) {
	for i := range dst.units {
		dst.units[i] = satEstimateAdd(dst.units[i], src.units[i])
	}
}

// addExpressionSubqueries attributes hidden expression subplans at the pipeline node that invokes
// them. Globally uncorrelated subqueries run once during folding; correlated ones run per estimated
// expression invocation.
func (db *engine) addExpressionSubqueries(dst *planEstimate, expr *rExpr, invocations int64, ctx *estimateCTECtx) {
	if expr == nil {
		return
	}
	if expr.kind == reSubquery || expr.kind == reInitPlan {
		if join := expr.existence; join != nil {
			addPlanEstimateUnits(dst, join.estimate(invocations))
			return
		}
		// A marked uncorrelated subquery (reInitPlan) still runs once in the statement, as an
		// unmarked uncorrelated one does: the estimate counts it once either way, so DML EXPLAIN and
		// execution, which plan after marking, show the same total as a plan made before it.
		db.addExpressionSubqueries(dst, expr.lhs, invocations, ctx)
		if expr.subPlan != nil {
			count := int64(1)
			if expr.kind == reSubquery && queryPlanReferencesOuter(expr.subPlan, 0) {
				count = invocations
			}
			subplan := db.estimateQueryPlan(*expr.subPlan, ctx)
			addPlanEstimateUnits(dst, repeatPlanEstimate(subplan.root, count))
		}
		return
	}
	if (expr.kind == reAnd || expr.kind == reOr) && expr.lhs.kind == expr.kind {
		// A left-deep AND / OR chain (an IN list's desugar, grammar.md §20) is walked along its
		// left spine iteratively, not by recursing into each lhs, so the stack does not grow with
		// the chain (cost.md §7f); the order — the deepest lhs, then each rhs from the deepest
		// node up — is the recursive one's.
		var spine []*rExpr
		node := expr
		for node.kind == expr.kind {
			spine = append(spine, node)
			node = node.lhs
		}
		db.addExpressionSubqueries(dst, node, invocations, ctx)
		for i := len(spine) - 1; i >= 0; i-- {
			db.addExpressionSubqueries(dst, spine[i].rhs, invocations, ctx)
		}
		return
	}
	for c := range expr.children {
		db.addExpressionSubqueries(dst, c, invocations, ctx)
	}
}

func (db *engine) addExpressionListSubqueries(dst *planEstimate, exprs []*rExpr, invocations int64, ctx *estimateCTECtx) {
	for _, expr := range exprs {
		db.addExpressionSubqueries(dst, expr, invocations, ctx)
	}
}

func satEstimatePow(base int64, exponent int) int64 {
	result := int64(1)
	for i := 0; i < exponent; i++ {
		result = satEstimateMul(result, base)
	}
	return result
}

func windowRows(rows int64, limit, offset *int64) int64 {
	rows = clampEstimate(rows)
	if offset != nil {
		if *offset >= rows {
			rows = 0
		} else {
			rows -= *offset
		}
	}
	if limit != nil && *limit < rows {
		rows = *limit
	}
	return rows
}

// requiredEstimateInput is the rows a filtered streaming scan expects to read to deliver target
// survivors (estimator.md §8.3). The survivors S are the filter applied once to the logical
// population and capped by the scan's maximum rows N, exactly as the Filter node's rows are. Taken
// as placed at random in scan order, the target-th survivor's expected position is
// target × (N + 1) / (S + 1), so the scan reads min(N, ceil(target × (N + 1) / (S + 1))); fewer
// survivors than target read every row.
func requiredEstimateInput(selectivity selectivityExpr, target, maximum, logical int64) int64 {
	target, maximum = clampEstimate(target), clampEstimate(maximum)
	if target == 0 || maximum == 0 {
		return 0
	}
	survivors := min64(estimateSelectivity(selectivity, logical), maximum)
	if survivors < target {
		return maximum
	}
	return min64(maximum, ceilEstimateMulDiv(target, satEstimateAdd(maximum, 1), satEstimateAdd(survivors, 1)))
}

func (db *engine) capStreamingScanEstimate(plan *estimatedPlan, sp *selectPlan, cap int64) {
	if len(sp.rels) != 1 || len(plan.nodes) == 0 {
		return
	}
	cap = clampEstimate(cap)
	oldRows := plan.root.units[estimatorUnitStorageRowRead]
	if cap > oldRows {
		cap = oldRows
	}
	if cap == oldRows {
		return
	}
	delta := oldRows - cap
	plan.root.rows = cap
	plan.root.units[estimatorUnitStorageRowRead] = cap
	rel := sp.rels[0]
	store := db.lkpStoreScoped(rel.db, rel.tableName)
	if store != nil {
		height := int64(store.Height())
		bound := sp.phys.relBounds[0]
		indexFetch := bound != nil && (bound.index != nil || bound.gin != nil || bound.gist != nil || bound.indexSet != nil)
		if plan.root.units[estimatorUnitIndexCover] > 0 {
			// The entire overlapping index page block is charged on open.
			plan.root.units[estimatorUnitIndexCover] = cap
		} else if indexFetch {
			reduction := satEstimateMul(delta, height)
			if reduction > plan.root.units[estimatorUnitPageRead] {
				reduction = plan.root.units[estimatorUnitPageRead]
			}
			plan.root.units[estimatorUnitPageRead] -= reduction
			if cap < plan.root.units[estimatorUnitIndexFetch] {
				plan.root.units[estimatorUnitIndexFetch] = cap
			}
		} else if sp.phys.indexOrder != nil && bound == nil {
			if indexStore := db.relationSnap(rel.db, rel.tableName).indexStore(sp.phys.indexOrder.nameKey); indexStore != nil {
				indexPages := clampEstimatedPages(cap, int64(indexStore.NodeCount()), int64(indexStore.Height()))
				plan.root.units[estimatorUnitPageRead] = satEstimateAdd(indexPages, satEstimateMul(cap, height))
				plan.root.units[estimatorUnitIndexFetch] = cap
			}
		} else {
			pages := clampEstimatedPages(cap, int64(store.NodeCount()), height)
			if pages < plan.root.units[estimatorUnitPageRead] {
				plan.root.units[estimatorUnitPageRead] = pages
			}
			// A streaming PK interval set starts only the point intervals the prefix needs.
			if bound != nil && bound.pkSet != nil && cap < plan.root.units[estimatorUnitIndexFetch] {
				plan.root.units[estimatorUnitIndexFetch] = cap
			}
		}
	}
	plan.nodes[0] = plan.root
}

// capHostSetEstimate caps a streamed set-returning host call's estimate at the rows its LIMIT window
// pulls: its generated rows and their declared cost.
func capHostSetEstimate(plan *estimatedPlan, sp *selectPlan, cap int64) {
	if len(plan.nodes) == 0 {
		return
	}
	cap = clampEstimate(cap)
	rows := plan.root.units[estimatorUnitGeneratedRow]
	if cap >= rows {
		return
	}
	delta := rows - cap
	plan.root.rows = cap
	plan.root.units[estimatorUnitGeneratedRow] = cap
	reduction := satEstimateMul(delta, sp.rels[0].srf.args[0].hostCost)
	if reduction > plan.root.units[estimatorUnitOperatorEval] {
		reduction = plan.root.units[estimatorUnitOperatorEval]
	}
	plan.root.units[estimatorUnitOperatorEval] -= reduction
	plan.nodes[0] = plan.root
}

func scanCandidateForBound(bound *scanBound, residual *rExpr) scanCandidate {
	kind, name := scanCandidateFull, ""
	switch {
	case bound == nil:
	case bound.pk != nil:
		kind = scanCandidatePK
	case bound.index != nil:
		kind, name = scanCandidateBtree, bound.index.nameKey
	case bound.gist != nil:
		kind, name = scanCandidateGist, bound.gist.nameKey
	case bound.gin != nil:
		kind, name = scanCandidateGin, bound.gin.nameKey
	case bound.pkSet != nil:
		kind = scanCandidatePKInterval
	case bound.indexSet != nil:
		kind, name = scanCandidateIndexInterval, bound.indexSet.nameKey
	}
	return scanCandidate{
		identity: scanCandidateIdentity{kind: kind, indexName: name},
		bound:    bound, residual: residual,
	}
}

func (db *engine) estimateSelectedScan(rel scopeRel, bound *scanBound, residual *rExpr) planEstimate {
	return db.estimateBoundScan(rel, bound, residual, false)
}

func (db *engine) estimateBoundScan(rel scopeRel, bound *scanBound, residual *rExpr, covered bool) planEstimate {
	candidate := scanCandidateForBound(bound, residual)
	inventory := db.estimateScanInventory([]scanCandidate{candidate}, rel, false)
	if len(inventory.estimates) == 0 {
		return planEstimate{}
	}
	return inventory.estimates[0].scanEstimate(bound, inventory.population, covered)
}

// Only a complete SELECT determines which B-tree hits skip the table.
// Endpoint probes prove this separately, even for a non-integer PK.
func (db *engine) coversIndexRead(sp *selectPlan, ri int, bound *scanBound) bool {
	if bound == nil || bound.index == nil || bound.index.countOnly {
		return false
	}
	if bound.index.endpoint != nil {
		return true
	}
	if bound.index.foldColumn != nil {
		return bound.index.foldOperand != nil
	}
	if ri >= len(sp.relMasks) {
		return false
	}
	rel := sp.rels[ri]
	table, ok := db.lkpTableScoped(rel.db, rel.tableName)
	return ok && integerCover(table, bound.index.nameKey, sp.relMasks[ri]) != nil
}

// Copy only the access work. Filter and projection are priced at their
// actual stages in the pipeline, after any streaming prefix adjustment.
func (e candidateEstimate) scanEstimate(bound *scanBound, logicalRows int64, covered bool) planEstimate {
	e.units[estimatorUnitOperatorEval] = 0
	e.units[estimatorUnitRowProduced] = 0
	rows := e.units[estimatorUnitStorageRowRead]
	if covered || (bound != nil && bound.index != nil && bound.index.countOnly) {
		e.units[estimatorUnitPageRead] = e.accessPages
		e.units[estimatorUnitIndexFetch] = 0
		if covered {
			e.units[estimatorUnitIndexCover] = rows
		} else {
			e.units[estimatorUnitStorageRowRead] = satEstimateAdd(rows, 31) / 32
		}
	}
	return planEstimate{
		rows: rows, logicalRows: logicalRows,
		units: e.units,
	}
}

func (db *engine) planRelScope(rel planRel) (scopeRel, bool) {
	if rel.derived != nil || rel.cte != nil || rel.srf != nil {
		return scopeRel{}, false
	}
	table, ok := db.lkpTableScoped(rel.db, rel.tableName)
	if !ok {
		return scopeRel{}, false
	}
	return scopeRel{label: rel.tableName, table: table, offset: rel.offset, db: rel.db}, true
}

func (db *engine) estimateColumnPopulation(sp *selectPlan, global int) (int, columnPopulation, bool) {
	for ordinal, rel := range sp.rels {
		if global < rel.offset || global >= rel.offset+rel.colCount {
			continue
		}
		scope, ok := db.planRelScope(rel)
		if !ok {
			break
		}
		population, fact := db.currentColumnPopulation(scope, global-rel.offset)
		return ordinal, population, fact != nil
	}
	return 0, columnPopulation{}, false
}

// estimateMergeOwner merges two expression owners (ordinal, state: 0 none, 1 one relation, 2 more
// than one).
func estimateMergeOwner(a, aState, b, bState int) (int, int) {
	if aState == 2 || bState == 2 || aState == 1 && bState == 1 && a != b {
		return 0, 2
	}
	if aState == 1 {
		return a, 1
	}
	if bState == 1 {
		return b, 1
	}
	return 0, 0
}

func estimateExpressionOwner(sp *selectPlan, expr *rExpr) (int, int) {
	if expr == nil {
		return 0, 0
	}
	merge := estimateMergeOwner
	switch expr.kind {
	case reColumn:
		for ordinal, rel := range sp.rels {
			if expr.index >= rel.offset && expr.index < rel.offset+rel.colCount {
				return ordinal, 1
			}
		}
	case reCompare, reDistinct, reLike, reAnd, reOr:
		a, as := estimateExpressionOwner(sp, expr.lhs)
		b, bs := estimateExpressionOwner(sp, expr.rhs)
		return merge(a, as, b, bs)
	case reInList:
		// The chain's owner: its operands merged left to right, as the nested pairs merge.
		a, as := estimateExpressionOwner(sp, expr.sargs[0])
		for _, operand := range expr.sargs[1:] {
			b, bs := estimateExpressionOwner(sp, operand)
			a, as = estimateMergeOwner(a, as, b, bs)
		}
		return a, as
	case reNot, reIsNull:
		return estimateExpressionOwner(sp, expr.operand)
	case reInValues:
		return estimateExpressionOwner(sp, expr.lhs)
	case reScalarFunc:
		if expr.sfunc == sfOctetLength || expr.sfunc == sfBitLength {
			if arg := expr.metadataArg(); arg != nil && arg.level == 0 {
				return estimateExpressionOwner(sp, arg)
			}
		}
	// The GIN-served shapes, which GIN term statistics price (statistics.md §6.1).
	case reArrayFunc:
		if len(expr.sargs) == 2 {
			a, as := estimateExpressionOwner(sp, expr.sargs[0])
			b, bs := estimateExpressionOwner(sp, expr.sargs[1])
			return merge(a, as, b, bs)
		}
	case reQuantified, reJsonContains, reJsonHasKey:
		a, as := estimateExpressionOwner(sp, expr.lhs)
		b, bs := estimateExpressionOwner(sp, expr.rhs)
		return merge(a, as, b, bs)
	}
	return 0, 0
}

func (db *engine) estimatePredicateSelectivityWithStatistics(sp *selectPlan, expr *rExpr) selectivityExpr {
	return db.estimateJoinSelectivity(sp, expr, 0)
}

// joinEqualityDomain applies §7.3 to surviving inputs. Zero asks for the unfiltered domain.
func joinEqualityDomain(left, right columnPopulation, largerInput int64) int64 {
	domain := max(int64(1), *left.ndv, *right.ndv)
	if largerInput > 0 && domain <= min(left.rows, right.rows) {
		return min(domain, largerInput)
	}
	return domain
}

// Only conjuncts of an unbound ON condition see the surviving populations.
// An OR branch or a negated predicate makes no such restriction.
func (db *engine) estimateJoinSelectivity(sp *selectPlan, expr *rExpr, largerInput int64) selectivityExpr {
	if expr == nil {
		return selectivityExpr{kind: selectivityAll}
	}
	if expr.kind == reCompare && expr.op == opEq && expr.lhs.kind == reColumn && expr.rhs.kind == reColumn {
		leftRel, left, leftOK := db.estimateColumnPopulation(sp, expr.lhs.index)
		rightRel, right, rightOK := db.estimateColumnPopulation(sp, expr.rhs.index)
		if leftOK && rightOK && leftRel != rightRel && left.ndv != nil && right.ndv != nil {
			population := satEstimateMul(left.rows, right.rows)
			denominator := joinEqualityDomain(left, right, largerInput)
			rows := ceilEstimateMulDiv(left.nonnullRows, right.nonnullRows, denominator)
			if rows > population {
				rows = population
			}
			return statisticsSelectivity(rows, population)
		}
	}
	if ordinal, state := estimateExpressionOwner(sp, expr); state == 1 {
		if scope, ok := db.planRelScope(sp.rels[ordinal]); ok {
			return db.predicateSelectivityWithStatistics(expr, scope)
		}
	}
	switch expr.kind {
	case reAnd:
		return db.estimateJoinSelectivity(sp, expr.lhs, largerInput).And(
			db.estimateJoinSelectivity(sp, expr.rhs, largerInput),
		)
	case reOr:
		return db.estimatePredicateSelectivityWithStatistics(sp, expr.lhs).Or(
			db.estimatePredicateSelectivityWithStatistics(sp, expr.rhs),
		)
	case reInList:
		// The left-deep chain's recursion, unrolled: descend the prefixes o1 … ok until one has a
		// single owning relation (priced by its statistics, as the chain's node is) or only o1 is
		// left, then OR in each later operand. The OR rule's capped sum is associative, so the parts
		// fold as a balanced tree (orSelectivities).
		operands := expr.sargs
		owners := make([]int, len(operands))
		states := make([]int, len(operands))
		for i, operand := range operands {
			own, ownState := estimateExpressionOwner(sp, operand)
			if i == 0 {
				owners[i], states[i] = own, ownState
			} else {
				owners[i], states[i] = estimateMergeOwner(owners[i-1], states[i-1], own, ownState)
			}
		}
		k := len(operands) - 1 // the whole list was not single-owned
		parts := make([]selectivityExpr, 0, len(operands))
		for {
			if k == 1 {
				parts = append(parts, db.estimatePredicateSelectivityWithStatistics(sp, operands[0]))
				break
			}
			if states[k-1] == 1 {
				if scope, ok := db.planRelScope(sp.rels[owners[k-1]]); ok {
					parts = append(parts, db.disjunctionSelectivityWithStatistics(operands[:k], scope))
					break
				}
			}
			k--
		}
		for _, operand := range operands[k:] {
			parts = append(parts, db.estimatePredicateSelectivityWithStatistics(sp, operand))
		}
		return orSelectivities(parts)
	case reNot:
		return db.estimatePredicateSelectivityWithStatistics(sp, expr.operand).Not()
	default:
		return predicateSelectivity(expr)
	}
}

// Do not multiply in a name (or any other dependent attribute) once
// its relation's complete primary key is already grouped.
func (db *engine) independentGroupKeys(sp *selectPlan) []int {
	keys := sp.groupKeys
	if len(sp.rels) < 2 || len(sp.groupSets) != 1 || slices.ContainsFunc(sp.joins, func(j planJoin) bool { return j.kind != joinInner }) {
		return keys
	}
	for _, r := range sp.rels {
		if r.srf != nil || r.derived != nil || r.cte != nil {
			continue
		}
		scope, ok := db.planRelScope(r)
		if !ok {
			continue
		}
		pk := scope.table.PKIndices()
		if len(pk) == 0 || slices.ContainsFunc(pk, func(c int) bool { return !slices.Contains(keys, c+r.offset) }) {
			continue
		}
		keys = slices.DeleteFunc(slices.Clone(keys), func(k int) bool { return k >= r.offset && k < r.offset+r.colCount && !slices.Contains(pk, k-r.offset) })
	}
	return keys
}

// Only a base input slot has catalog facts. Expression slots follow the input.
func (db *engine) estimateBaseColumn(sp *selectPlan, global int) (scopeRel, int, bool) {
	for _, r := range sp.rels {
		if global >= r.offset && global < r.offset+r.colCount {
			rel, ok := db.planRelScope(r)
			return rel, global - r.offset, ok
		}
	}
	return scopeRel{}, 0, false
}

func estimateGroupExprSlot(sp *selectPlan, key int) int {
	if n := len(sp.rels); n > 0 {
		last := sp.rels[n-1]
		key -= last.offset + last.colCount
	}
	if key < 0 || key >= len(sp.groupExprs) {
		return -1
	}
	return key
}

// Count both the states admitted to the aggregate and the rows passed to
// its parent. A negative count leaves that stage on its ordinary estimate.
func (db *engine) conditionalGroups(sp *selectPlan, input int64) (int64, int64) {
	if len(sp.rels) != 1 || len(sp.groupSets) != 1 || len(sp.groupKeys) != 1 {
		return -1, -1
	}
	j := estimateGroupExprSlot(sp, sp.groupKeys[0])
	if j < 0 {
		return -1, -1
	}
	e := sp.groupExprs[j]
	if e.kind != reCase || e.caseDecimal || len(e.caseArms) != 1 || e.caseEls.kind != reConstNull {
		return -1, -1
	}
	test, key := e.caseArms[0].cond, e.caseArms[0].result
	if test.kind != reCompare || test.kreg != nil || test.collation != nil ||
		test.lhs.kind != reColumn || test.rhs.kind != reConstInt {
		return -1, -1
	}
	d := int64(1)
	if key.kind == reArith && key.kreg == nil && key.op == opDiv && key.result.IsInteger() &&
		key.rhs.kind == reConstInt && key.rhs.cInt > 0 {
		d, key = key.rhs.cInt, key.lhs
	}
	if key.kind != reColumn || key.index == test.lhs.index {
		return -1, -1
	}
	rel, k, ok := db.estimateBaseColumn(sp, key.index)
	if !ok {
		return -1, -1
	}
	_, v, ok := db.estimateBaseColumn(sp, test.lhs.index)
	if !ok {
		return -1, -1
	}
	kt, vt := rel.table.Columns[k].Type, rel.table.Columns[v].Type
	if !kt.isScalar() || !kt.Scalar.IsInteger() || !vt.isScalar() || !vt.Scalar.IsInteger() {
		return -1, -1
	}
	taken := estimateSelectivity(db.predicateSelectivityWithStatistics(test, rel), input)
	st := db.currentColumnStatistics(rel, k)
	active := taken
	if st != nil {
		active = ceilEstimateMulDiv(taken, st.nonnullRows, st.rows)
	}
	buckets := db.quotientBuckets(rel, k, d, active, st)
	groups := buckets + boolInt64(active < input)
	if !matchingGroupSum(sp, test) {
		return groups, -1
	}
	// Every non-NULL key has only values of the required sign. The NULL
	// group can pass only if the THEN arm sent some values there too.
	return groups, buckets + boolInt64(active < taken)
}

func matchingGroupSum(sp *selectPlan, test *rExpr) bool {
	h := sp.having
	if h == nil || h.kind != reCompare || h.kreg != nil || h.collation != nil ||
		h.op != test.op || h.op != opGt && h.op != opLt ||
		test.rhs.cInt != 0 || h.rhs.kind != reConstInt || h.rhs.cInt != 0 || h.lhs.kind != reColumn {
		return false
	}
	i := h.lhs.index - len(sp.groupKeys)
	if i < 0 || i >= len(sp.aggSpecs) {
		return false
	}
	a := sp.aggSpecs[i]
	return (a.plan == planSumInt || a.plan == planSumDecimal) && !a.distinct && a.filter == nil &&
		a.operand.kind == reColumn && a.operand.index == test.lhs.index
}

// The difference fits in an unsigned word even across both signed extremes.
func integerBucketSpan(lo, hi int64) int64 {
	return int64(min(uint64(hi)-uint64(lo), uint64(maxEstimate-1))) + 1
}

func (db *engine) quotientBuckets(rel scopeRel, k int, d, active int64, st *currentColumnStatistics) int64 {
	if active == 0 {
		return 0
	}
	if pk := rel.table.PKIndices(); d == 1 && len(pk) == 1 && pk[0] == k {
		return active
	}
	if st == nil || st.ndv == nil {
		t := rel.table.Columns[k].Type.Scalar
		upper := min(active, integerBucketSpan(t.Min()/d, t.Max()/d))
		return upper/2 + upper%2
	}
	buckets := min(active, *st.ndv)
	if d == 1 || !st.completeMCV && len(st.histogram) == 0 {
		return buckets
	}
	mcv := db.columnStatisticsScoped(rel.db, rel.table.Name, k).MCV
	if st.completeMCV {
		seen := make(map[int64]struct{}, len(mcv))
		for _, m := range mcv {
			seen[m.Value.Value.num/d] = struct{}{}
		}
		return min(buckets, int64(len(seen)))
	}
	// The histogram excludes the most common values, including any
	// extremes they account for.
	lo, hi := st.histogram[0].Value.num, st.histogram[len(st.histogram)-1].Value.num
	for _, m := range mcv {
		lo, hi = min(lo, m.Value.Value.num), max(hi, m.Value.Value.num)
	}
	return min(buckets, integerBucketSpan(lo/d, hi/d))
}

// Project only bounded statistics values. A duplicate histogram endpoint
// says nothing about whether a substring collapses different inputs.
func (db *engine) substringBuckets(sp *selectPlan, e *rExpr) (buckets int64, offset int) {
	if e.kind != reScalarFunc || e.sfunc != sfSubstr || len(e.sargs) != 3 || e.sargs[0].kind != reColumn {
		return -1, -1
	}
	start, length := estimatorValue(e.sargs[1]), estimatorValue(e.sargs[2])
	if start == nil || start.kind != reConstInt || start.cInt < 1 || start.cInt > statisticsMaxValueBytes ||
		length == nil || length.kind != reConstInt || length.cInt < 0 || length.cInt > statisticsMaxValueBytes {
		return -1, -1
	}
	rel, col, ok := db.estimateBaseColumn(sp, e.sargs[0].index)
	if !ok || !rel.table.Columns[col].Type.IsText() || rel.table.Columns[col].Collation != "" {
		return -1, -1
	}
	st := db.currentColumnStatistics(rel, col)
	if st == nil || st.ndv == nil || !st.completeMCV && len(st.histogram) == 0 {
		return -1, -1
	}
	seen := make(map[string]string)
	collapsed := false
	observe := func(v statisticsValue) {
		source := v.Value.str()
		key, _ := substrChars(source, start.cInt, &length.cInt) // nonnegative length checked above
		if old, found := seen[key]; found && old != source {
			collapsed = true
		}
		seen[key] = source
	}
	for _, m := range db.columnStatisticsScoped(rel.db, rel.table.Name, col).MCV {
		observe(m.Value)
	}
	for _, v := range st.histogram {
		observe(v)
	}
	if len(seen) == 0 || !st.completeMCV && !collapsed {
		return -1, -1
	}
	buckets = min(int64(len(seen)), *st.ndv)
	if st.nullRows > 0 {
		buckets++
	}
	return buckets, rel.offset
}

// Split at most two keys, so a wide GROUP BY has at most four partitions.
// Rare combinations can only fill as many buckets as they have rows.
type bucketPartition struct {
	rows, buckets int64
}

func splitBuckets(parts []bucketPartition, buckets int64, st *currentColumnStatistics) []bucketPartition {
	if st != nil && len(parts) < cap(parts) && len(st.mcv) > 0 && int64(len(st.mcv)) < buckets {
		common := st.nonnullRows - st.residual
		if common > 0 && common < st.rows {
			n := int64(len(st.mcv))
			for i, p := range parts {
				rows := ceilEstimateMulDiv(p.rows, common, st.rows)
				parts[i] = bucketPartition{rows, satEstimateMul(p.buckets, n)}
				parts = append(parts, bucketPartition{p.rows - rows, satEstimateMul(p.buckets, buckets-n)})
			}
			return parts
		}
	}
	for i := range parts {
		parts[i].buckets = satEstimateMul(parts[i].buckets, buckets)
	}
	return parts
}

// Preserve known buckets even when a sibling key has no statistics.
func (db *engine) estimateBuckets(sp *selectPlan, keys []int, input int64, skipNull int) int64 {
	if len(keys) == 0 {
		return 1
	}
	if len(sp.rels) == 1 {
		if rel, ok := db.planRelScope(sp.rels[0]); ok {
			pk := rel.table.PKIndices()
			if len(pk) > 0 && !slices.ContainsFunc(pk, func(i int) bool { return !slices.Contains(keys, i+rel.offset) }) {
				return input
			}
		}
	}
	groups := int64(1)
	unknown := defaultDistinctValues
	var storage [4]bucketPartition
	storage[0] = bucketPartition{input, 1}
	parts := storage[:1]
	owner := -1
	partition := slices.ContainsFunc(keys[1:], func(k int) bool { return k != keys[0] })
	for i, k := range keys {
		if slices.Contains(keys[:i], k) {
			continue
		}
		buckets := int64(-1)
		offset := -1
		var st *currentColumnStatistics
		if rel, col, ok := db.estimateBaseColumn(sp, k); ok {
			offset = rel.offset
			st = db.currentColumnStatistics(rel, col)
			if st != nil && st.ndv != nil {
				buckets = *st.ndv
				if k != skipNull && st.nullRows > 0 {
					buckets = satEstimateAdd(buckets, 1)
				}
			} else if rel.table.Columns[col].Type.IsBool() {
				buckets = 2
				if k != skipNull {
					buckets++
				}
			}
		}
		if j := estimateGroupExprSlot(sp, k); j >= 0 {
			if e := sp.groupExprs[j]; e.kind == reArith && e.op == opMod && e.result.IsInteger() {
				if d := estimatorValue(e.rhs); d != nil && d.kind == reConstInt && d.cInt > 0 && d.cInt <= defaultDistinctValues/2 {
					buckets = 2 * d.cInt
				}
			} else {
				buckets, offset = db.substringBuckets(sp, e)
			}
		}
		if buckets < 0 {
			buckets = unknown
			unknown = additionalKeyBuckets
		}
		groups = satEstimateMul(groups, buckets)
		if offset < 0 || owner >= 0 && owner != offset {
			partition = false
		}
		if partition {
			owner = offset
			parts = splitBuckets(parts, buckets, st)
		}
	}
	if partition && len(parts) > 1 {
		groups = 0
		for _, p := range parts {
			groups = satEstimateAdd(groups, min(p.rows, p.buckets))
		}
	}
	return min(groups, input)
}

// Tree density is a proxy for the inline width of wide, unanalyzed columns
// (estimator.md §11.1). No per-table count of uncompressed bytes is stored.
func (db *engine) wideTableDensity(rel scopeRel) int64 {
	if rel.db != nil {
		return 0
	}
	if table := db.lkpStoreScoped(rel.db, rel.table.Name); table != nil {
		if n, known := table.Count(); known && n >= defaultDistinctValues {
			width := satEstimateMul(int64(table.NodeCount()), int64(db.pageSize)) / n / int64(len(rel.table.Columns))
			if width >= wideColumnBytes {
				return width
			}
		}
	}
	return 0
}

// Estimate total work after applying the per-value curve (estimator.md §11.1).
func (db *engine) estimatePayload(sp *selectPlan, key int, rows int64, unit int) int64 {
	if j := estimateGroupExprSlot(sp, key); j >= 0 && unit == estimatorUnitHashKey {
		ty, ok := resolvedToKeyType(sp.groupExprTypes[j])
		if !ok || !(ty.IsTextLike() || ty.IsBytea() || ty.IsDecimal()) {
			return 0
		}
		w := defaultPayloadBytes
		if e := sp.groupExprs[j]; e.kind == reScalarFunc && e.sfunc == sfSubstr && len(e.sargs) == 3 {
			if n := estimatorValue(e.sargs[2]); n != nil && n.kind == reConstInt && n.cInt >= 0 {
				w = min(w, n.cInt)
			}
		}
		return satEstimateMul(rows, hashWork(w))
	}
	rel, col, ok := db.estimateBaseColumn(sp, key)
	if !ok || rows == 0 {
		return 0
	}
	ty := rel.table.Columns[col].Type
	if !ty.IsTextLike() && (unit == estimatorUnitValueBlock || !(ty.IsBytea() || ty.IsDecimal())) {
		return 0
	}
	width := defaultPayloadBytes
	st := db.currentColumnStatistics(rel, col)
	if st != nil {
		rows = ceilEstimateMulDiv(st.nonnullRows, rows, st.rows)
		if st.averageWidth != nil && !ty.IsDecimal() {
			width = *st.averageWidth
		}
	} else if !ty.IsDecimal() {
		if density := db.wideTableDensity(rel); density != 0 {
			width = density
		}
	}
	switch unit {
	case estimatorUnitHashKey:
		width = hashWork(width)
	case estimatorUnitValueBlock:
		width /= characterBytesPerBlock
	}
	return satEstimateMul(width, rows)
}

func (db *engine) estimateAggregateTraversal(sp *selectPlan, e *rExpr, rows int64) int64 {
	// Only the sole WHERE predicate on this table proves a width interval
	// for the aggregate input. The predicate itself reads the original rows.
	if len(sp.rels) == 1 && sp.filter != nil && e != nil && e.kind == reScalarFunc && e.sfunc == sfLength {
		if arg := e.metadataArg(); arg != nil && arg.level == 0 {
			if rel, _, ok := db.estimateBaseColumn(sp, arg.index); ok {
				if size, ok := db.estimateSizeFilter(sp.filter, rel, arg.index); ok {
					return satEstimateMul(rows, size.width/characterBytesPerBlock)
				}
			}
		}
	}
	return db.estimateTraversal(sp, e, rows)
}

func (db *engine) estimateElements(sp *selectPlan, arg *rExpr) int64 {
	if n, ok := estimatorKnownArrayLen(arg); ok {
		return n
	}
	if arg.kind != reColumn {
		return defaultArrayElements
	}
	if rel, col, ok := db.estimateBaseColumn(sp, arg.index); ok {
		if fact := db.columnStatisticsScoped(rel.db, rel.table.Name, col); fact != nil && fact.Terms != nil && fact.AnalyzedRows > fact.NullCount {
			return ceilEstimateMulDiv(1, fact.Terms.Occurrences, fact.AnalyzedRows-fact.NullCount)
		}
	}
	return defaultStoredElements
}

func (db *engine) estimateTraversal(sp *selectPlan, e *rExpr, rows int64) int64 {
	if e == nil || rows == 0 {
		return 0
	}
	if e.kind == reScalarFunc && e.sfunc == sfLength {
		a := e.sargs[0]
		if a.kind == reColumn {
			return db.estimatePayload(sp, a.index, rows, estimatorUnitValueBlock)
		}
		if v := estimatorValue(a); v != nil && (v.kind == reConstText || v.kind == reConstBpchar) {
			return satEstimateMul(int64(len(v.cText))/characterBytesPerBlock, rows)
		}
	}
	if e.kind == reArrayFunc && (e.afunc == afContains || e.afunc == afContainedBy || e.afunc == afOverlaps) {
		if estimatorIsNull(e.sargs[0]) || estimatorIsNull(e.sargs[1]) {
			return 0
		}
		a, b := db.estimateElements(sp, e.sargs[0]), db.estimateElements(sp, e.sargs[1])
		return satEstimateMul(rows, satEstimateAdd(satEstimateMul(4, satEstimateAdd(a, b)), satEstimateMul(a, b)))
	}
	if e.kind == reAnd || e.kind == reOr {
		var parts []*rExpr
		flattenEstimatorBoolean(e, e.kind, &parts)
		var n int64
		first := 0
		for i, p := range parts {
			work := db.estimateTraversal(sp, p, rows)
			if work == 0 {
				continue
			}
			if e.kind == reAnd && i > first {
				for _, prev := range parts[first:i] {
					rows = estimateSelectivity(predicateSelectivity(prev), rows)
				}
				first = i
				work = db.estimateTraversal(sp, p, rows)
			}
			n = satEstimateAdd(n, work)
		}
		return n
	}
	if e.kind == reCompare {
		return satEstimateAdd(db.estimateTraversal(sp, e.lhs, rows), db.estimateTraversal(sp, e.rhs, rows))
	}
	return 0
}

func (db *engine) estimateHashWidth(sp *selectPlan, global int, ty dataType) int64 {
	if w := ty.peelWidth(); w > 0 {
		return int64(w)
	}
	if _, statistics, ok := db.estimateColumnPopulation(sp, global); ok && statistics.averageWidth != nil {
		return max64(1, *statistics.averageWidth)
	}
	return defaultVariableKeyBytes
}

// estimateNumericSeriesRows is the numeric generate_series with plan-time literal bounds/step
// (estimator.md §7.2): exact when every argument, taken at the largest of their scales, has an
// unscaled integer within i64 — the integer rule over those unscaled values. Any wider value keeps
// the default, so the estimate never does big-decimal division.
func estimateNumericSeriesRows(args []*rExpr) int64 {
	vals := make([]Decimal, 0, 3)
	for _, a := range args {
		if a.kind == reConstDecimal {
			vals = append(vals, *a.literal.decimal())
		} else {
			vals = append(vals, decimalFromInt64(a.cInt))
		}
	}
	if len(vals) == 2 {
		vals = append(vals, decimalFromInt64(1))
	}
	var scale uint32
	for _, v := range vals {
		scale = max(scale, v.scale)
	}
	var u [3]int64
	for i, v := range vals {
		x, ok := v.unscaledInt64(int32(scale))
		if !ok {
			return defaultSRFRows
		}
		u[i] = x
	}
	return seriesRows(u[0], u[1], u[2])
}

func estimateGenerateSeriesRows(srf *srfPlan) int64 {
	if srf.kind != srfGenerateSeries || len(srf.args) < 2 || len(srf.args) > 3 {
		return defaultSRFRows
	}
	// A bound parameter is a plan-time literal (estimator.md §6.1); an unbound one keeps the default.
	args := make([]*rExpr, len(srf.args))
	numeric := false
	for i, arg := range srf.args {
		args[i] = estimatorValue(arg)
		if args[i] == nil || (args[i].kind != reConstInt && args[i].kind != reConstDecimal) {
			return defaultSRFRows
		}
		numeric = numeric || args[i].kind == reConstDecimal
	}
	if numeric {
		return estimateNumericSeriesRows(args)
	}
	start, stop, step := args[0].cInt, args[1].cInt, int64(1)
	if len(args) == 3 {
		step = args[2].cInt
	}
	return seriesRows(start, stop, step)
}

// seriesRows is the exact element count of an integer series start..stop by step, clamped to
// MAX_ESTIMATE (estimator.md §7.2).
func seriesRows(start, stop, step int64) int64 {
	if step == 0 || (step > 0 && start > stop) || (step < 0 && start < stop) {
		return 0
	}
	// Unsigned distance avoids signed overflow at opposite i64 endpoints; clamp the quotient to
	// MAX_ESTIMATE, which is the public estimate domain.
	var distance uint64
	if start <= stop {
		distance = uint64(stop) - uint64(start)
	} else {
		distance = uint64(start) - uint64(stop)
	}
	stepMagnitude := uint64(step)
	if step < 0 {
		stepMagnitude = uint64(-(step + 1)) + 1
	}
	rows := distance/stepMagnitude + 1
	if rows > uint64(maxEstimate) {
		return maxEstimate
	}
	return int64(rows)
}

func (db *engine) estimateCatalogRows(srf *srfPlan) int64 {
	snap := db.snapForScope(srf.introspectScope)
	if snap == nil {
		return 0
	}
	switch srf.kind {
	case srfJedSequences:
		return satEstimateAdd(0, int64(len(snap.sequences)))
	case srfJedTypes:
		return satEstimateAdd(0, int64(len(snap.types)+len(snap.domains)+len(snap.enums)))
	case srfJedFunctions:
		return satEstimateAdd(0, int64(len(snap.functions)))
	case srfJedOperators:
		return satEstimateAdd(0, int64(len(snap.operators)))
	case srfJedAggregates:
		return satEstimateAdd(0, int64(len(snap.aggregates)))
	case srfJedCasts:
		return satEstimateAdd(0, int64(len(snap.casts)))
	case srfJedViews, srfJedMatviews:
		materialized := srf.kind == srfJedMatviews
		var rows int64
		for _, v := range snap.views {
			if v.Materialized == materialized {
				rows = satEstimateAdd(rows, 1)
			}
		}
		return rows
	case srfJedTypeFields:
		var rows int64
		for _, ct := range snap.types {
			rows = satEstimateAdd(rows, int64(len(ct.Fields)))
		}
		return rows
	}
	var rows int64
	// jed_columns lists the main database's view columns after its tables' (introspection.md §5).
	if srf.kind == srfJedColumns && (srf.introspectScope == "main" || srf.introspectScope == "temp") {
		for _, view := range snap.viewsSorted() {
			if !view.Materialized {
				rows = satEstimateAdd(rows, int64(len(view.Columns)))
			}
		}
	}
	for _, table := range snap.tablesSorted() {
		switch srf.kind {
		case srfJedTables:
			// A materialized view's table half is not a jed_tables row (§5.5).
			if snap.matview(table.Name) == nil {
				rows = satEstimateAdd(rows, 1)
			}
		case srfJedColumns:
			rows = satEstimateAdd(rows, int64(len(table.Columns)))
		case srfJedIndexes:
			rows = satEstimateAdd(rows, int64(len(table.Indexes)))
		case srfJedConstraints:
			rows = satEstimateAdd(rows, int64(len(table.Checks)+len(table.ForeignKeys)+len(table.Exclusions)))
			for _, index := range table.Indexes {
				if index.isUniqueConstraint() {
					rows = satEstimateAdd(rows, 1)
				}
			}
		case srfJedStatistics:
			rows = satEstimateAdd(rows, int64(len(snap.statistics[table.Name])))
		}
	}
	return rows
}

// estimateRelation estimates one FROM relation as the executor reads it. A WHERE contradiction
// reads no relation (planner.md §3.1), so its whole rendered subtree estimates zero.
func (db *engine) estimateRelation(sp *selectPlan, index int, ctx *estimateCTECtx) estimatedPlan {
	plan := db.estimateRelationRead(sp, index, ctx)
	if sp.whereContradiction() {
		plan.root = planEstimate{}
		for i := range plan.nodes {
			plan.nodes[i] = planEstimate{}
		}
	}
	return plan
}

func (db *engine) estimateRelationRead(sp *selectPlan, index int, ctx *estimateCTECtx) estimatedPlan {
	rel := sp.rels[index]
	if rel.srf == nil && rel.cte == nil && rel.derived == nil {
		return db.estimateRelationProduced(sp, index, ctx)
	}
	plan := db.estimateRelationProduced(sp, index, ctx)
	// A computed relation's scan-pushed filter (planner.md §3.2) runs once over each produced row R:
	// it adds nodes(F) × R operator_eval to the relation's node, and its selectivity shapes the
	// logical rows, which cap the delivered rows.
	if pushed, _ := sp.pushedFilter(index); pushed != nil {
		produced := plan.root.rows
		plan.root.logicalRows = estimateSelectivity(db.estimatePredicateSelectivityWithStatistics(sp, pushed), plan.root.logicalRows)
		plan.root.rows = min64(plan.root.logicalRows, produced)
		addPlanUnit(&plan.root, estimatorUnitOperatorEval, satEstimateMul(estimatorOperatorNodes(pushed), produced))
		plan.nodes[0] = plan.root
	}
	return plan
}

// An unbounded ordered walk starts from the full scan's population but
// walks the secondary index, decoding covered entries directly.
func (db *engine) priceIndexOrder(estimate *planEstimate, sp *selectPlan) {
	rel, order := sp.rels[0], sp.phys.indexOrder
	if store := db.lkpStoreScoped(rel.db, rel.tableName); store != nil {
		if indexStore := db.relationSnap(rel.db, rel.tableName).indexStore(order.nameKey); indexStore != nil {
			def, _ := db.lkpTableScoped(rel.db, rel.tableName)
			if len(sp.relMasks) > 0 && integerCover(def, order.nameKey, sp.relMasks[0]) != nil {
				estimate.units[estimatorUnitPageRead] = int64(indexStore.NodeCount())
				estimate.units[estimatorUnitIndexCover] = estimate.rows
				return
			}
			estimate.units[estimatorUnitPageRead] = satEstimateAdd(
				int64(indexStore.NodeCount()), satEstimateMul(estimate.rows, int64(store.Height())),
			)
			estimate.units[estimatorUnitIndexFetch] = estimate.rows
		}
	}
}

func (db *engine) estimateRelationProduced(sp *selectPlan, index int, ctx *estimateCTECtx) estimatedPlan {
	rel := sp.rels[index]
	switch {
	case rel.derived != nil:
		body := db.estimateQueryPlan(*rel.derived, ctx)
		return parentEstimatedPlan(body.root, body)
	case rel.cte != nil && ctx != nil && *rel.cte >= ctx.base && *rel.cte-ctx.base < len(ctx.bodies):
		slot := *rel.cte - ctx.base
		body := ctx.bodies[slot]
		if slot < len(ctx.modes) && ctx.modes[slot] == cteMaterialize {
			e := planEstimate{rows: body.root.rows, logicalRows: body.root.rows}
			addPlanUnit(&e, estimatorUnitCteScanRow, body.root.rows)
			return leafEstimatedPlan(e)
		}
		return leafEstimatedPlan(body.root)
	case rel.cte != nil:
		return leafEstimatedPlan(planEstimate{rows: rel.cteRows, logicalRows: rel.cteRows})
	case rel.srf != nil && rel.srf.kind == srfHost:
		// A set-returning host call (host_srf.go): its declared ROWS, each row one generated_row and
		// the function's declared cost (counted as operator_eval, as a host call's cost is), its
		// arguments once.
		call := rel.srf.args[0]
		rows := rel.srf.hostRows
		e := planEstimate{rows: rows, logicalRows: rows}
		addPlanUnit(&e, estimatorUnitGeneratedRow, rows)
		addPlanUnit(&e, estimatorUnitOperatorEval, satEstimateAdd(sumExprNodes(call.sargs), satEstimateMul(rows, call.hostCost)))
		db.addExpressionListSubqueries(&e, call.sargs, 1, ctx)
		return leafEstimatedPlan(e)
	case rel.srf != nil:
		rows := defaultSRFRows
		if rel.srf.kind == srfScalar {
			rows = 1
		} else if rel.srf.kind == srfUnnest || rel.srf.kind == srfUnnestRecord {
			rows = db.estimateElements(sp, rel.srf.args[0])
		} else if rel.srf.kind == srfGenerateSeries {
			rows = estimateGenerateSeriesRows(rel.srf)
		} else if rel.srf.kind >= srfJedTables {
			rows = db.estimateCatalogRows(rel.srf)
		}
		e := planEstimate{rows: rows, logicalRows: rows}
		addPlanUnit(&e, estimatorUnitGeneratedRow, rows)
		addPlanUnit(&e, estimatorUnitOperatorEval, sumExprNodes(rel.srf.args))
		db.addExpressionListSubqueries(&e, rel.srf.args, 1, ctx)
		return leafEstimatedPlan(e)
	default:
		scopeRel, ok := db.planRelScope(rel)
		if !ok {
			return leafEstimatedPlan(planEstimate{})
		}
		bound := sp.phys.relBounds[index]
		if index < len(sp.phys.relINLBounds) && sp.phys.relINLBounds[index] != nil {
			bound = sp.phys.relINLBounds[index]
		}
		estimate := db.estimateBoundScan(scopeRel, bound, sp.accessPredicate(), db.coversIndexRead(sp, index, bound))
		if index == 0 && bound == nil && sp.phys.indexOrder != nil {
			db.priceIndexOrder(&estimate, sp)
		}
		// A pushed WHERE filter (planner.md §3.2) runs on every row the access path delivers. Its
		// logical selectivity applies once to the relation's logical population; the delivered rows
		// are that, capped by the scan rows — except an index-nested-loop inner, whose per-call scan
		// is bounded by the join key rather than the filter, so the filter scales those rows.
		if pushed, _ := sp.pushedFilter(index); pushed != nil && rel.cte == nil {
			scanRows := estimate.rows
			selectivity := db.estimatePredicateSelectivityWithStatistics(sp, pushed)
			estimate.logicalRows = estimateSelectivity(selectivity, estimate.logicalRows)
			if index < len(sp.phys.relINLBounds) && sp.phys.relINLBounds[index] != nil {
				estimate.rows = estimateSelectivity(selectivity, scanRows)
			} else {
				estimate.rows = min64(estimate.logicalRows, scanRows)
			}
			addPlanUnit(&estimate, estimatorUnitOperatorEval, satEstimateMul(estimatorOperatorNodes(pushed), scanRows))
		}
		return leafEstimatedPlan(estimate)
	}
}

func (db *engine) joinEstimatedRows(sp *selectPlan, kind joinKind, on *rExpr, physicalPairs, logicalPairs, preservedLeft, preservedRight, largerInput int64, boundByOuter bool) (int64, int64) {
	physicalRows, logicalRows := physicalPairs, logicalPairs
	if on != nil && !boundByOuter {
		selectivity := db.estimateJoinSelectivity(sp, on, largerInput)
		physicalRows = estimateSelectivity(selectivity, physicalPairs)
		logicalRows = estimateSelectivity(selectivity, logicalPairs)
	}
	switch kind {
	case joinLeft:
		if physicalRows < preservedLeft {
			physicalRows = preservedLeft
		}
		if logicalRows < preservedLeft {
			logicalRows = preservedLeft
		}
	case joinRight:
		if physicalRows < preservedRight {
			physicalRows = preservedRight
		}
		if logicalRows < preservedRight {
			logicalRows = preservedRight
		}
	case joinFull:
		preserved := preservedLeft
		if preservedRight > preserved {
			preserved = preservedRight
		}
		if physicalRows < preserved {
			physicalRows = preserved
		}
		if logicalRows < preserved {
			logicalRows = preserved
		}
	}
	return physicalRows, logicalRows
}

// A complete primary key admits at most one match per opposite row. Only
// the first step can prove this for the probe side: a joined prefix may repeat keys.
func (db *engine) capHashMatches(sp *selectPlan, n int, hash *hashJoinPlan, outer, inner planEstimate, rows, logical int64) (int64, int64) {
	covers := func(position int, build bool) bool {
		rel := sp.rels[physicalRelOrdinal(sp, position)]
		if rel.srf != nil || rel.derived != nil || rel.cte != nil {
			return false
		}
		scope, ok := db.planRelScope(rel)
		if !ok || len(scope.table.PKIndices()) == 0 {
			return false
		}
		for _, column := range scope.table.PKIndices() {
			if !slices.ContainsFunc(hash.keys, func(key hashJoinKey) bool {
				if build {
					return key.right == rel.offset+column
				}
				return key.left == rel.offset+column
			}) {
				return false
			}
		}
		return true
	}
	if covers(n-1, true) {
		rows, logical = min64(rows, outer.rows), min64(logical, outer.logicalRows)
	}
	if n == 2 && covers(0, false) {
		rows, logical = min64(rows, inner.rows), min64(logical, inner.logicalRows)
	}
	return rows, logical
}

func (db *engine) addHashJoinUnits(root *planEstimate, sp *selectPlan, hash *hashJoinPlan, buildRows, outerCalls, matches int64) {
	var buildWork, probeWork, framedBytes int64
	for _, key := range hash.keys {
		buildWidth := db.estimateHashWidth(sp, key.right, key.ty)
		probeWidth := db.estimateHashWidth(sp, key.left, key.ty)
		buildWork = satEstimateAdd(buildWork, hashJoinWork(buildWidth))
		probeWork = satEstimateAdd(probeWork, hashJoinWork(probeWidth))
		framedBytes = satEstimateAdd(framedBytes, satEstimateAdd(4, min64(buildWidth, probeWidth)))
	}
	addPlanUnit(root, estimatorUnitHashBuild, satEstimateMul(buildRows, buildWork))
	addPlanUnit(root, estimatorUnitHashProbe, satEstimateAdd(satEstimateMul(outerCalls, probeWork), satEstimateMul(matches, hashJoinWork(framedBytes))))
}

// probePopulation separates per-probe work from work per actual index match (§10.1).
// A zero calls value keeps ordinary per-call estimation for unsupported accesses.
type probePopulation struct {
	calls, reads, rows int64
	filterNodes        int64
	secondary          bool
	tableHeight        int64
}

func (db *engine) estimateProbePopulation(sp *selectPlan, ordinal int, calls int64, leaf planEstimate) probePopulation {
	if calls == 0 || leaf.units[estimatorUnitStorageRowRead] == 0 || ordinal >= len(sp.phys.relINLBounds) {
		return probePopulation{}
	}
	bound := sp.phys.relINLBounds[ordinal]
	if bound == nil {
		return probePopulation{}
	}
	scope, ok := db.planRelScope(sp.rels[ordinal])
	if !ok {
		return probePopulation{}
	}
	column, unique := -1, false
	var sources []*rExpr
	switch {
	case bound.pk != nil:
		pk := bound.pk
		if len(pk.eqCols) != 1 || len(pk.rangeTerms) != 0 || len(pk.eqCols[0].ranges) != 0 {
			return probePopulation{}
		}
		column = scope.table.ColumnIndex(pk.eqCols[0].name)
		sources, unique = pk.eqCols[0].srcs, pk.memberCount == 1
	case bound.index != nil:
		ix := bound.index
		if len(ix.eqCols) != 1 || len(ix.rangeTerms) != 0 || ix.countOnly || ix.endpoint != nil {
			return probePopulation{}
		}
		for _, def := range scope.table.Indexes {
			if def.Name == ix.nameKey && def.Kind == indexBtree && def.Predicate == nil {
				if column, ok = def.Keys[0].asColumn(); !ok {
					return probePopulation{}
				}
				sources, unique = ix.eqCols[0].srcs, def.Unique && len(def.Keys) == 1
				break
			}
		}
	}
	if column < 0 || len(sources) != 1 || sources[0].kind != reColumn {
		return probePopulation{}
	}
	inner, _ := db.currentColumnPopulation(scope, column)
	if inner.ndv == nil {
		return probePopulation{}
	}
	other, outer, ok := db.estimateColumnPopulation(sp, sources[0].index)
	if !ok || other == ordinal || outer.ndv == nil {
		return probePopulation{}
	}
	domain := joinEqualityDomain(outer, inner, 0)
	eligible := ceilEstimateMulDiv(calls, outer.nonnullRows, outer.rows)
	reads := ceilEstimateMulDiv(eligible, inner.nonnullRows, domain)
	if unique {
		reads = min(reads, eligible)
	}
	domain = joinEqualityDomain(outer, inner, max(calls, leaf.logicalRows))
	surviving := ceilEstimateMulDiv(leaf.logicalRows, inner.nonnullRows, inner.rows)
	rows := min(reads, ceilEstimateMulDiv(eligible, surviving, domain))
	filter, _ := sp.pushedFilter(ordinal)
	probe := probePopulation{calls: calls, reads: reads, rows: rows, filterNodes: estimatorOperatorNodes(filter), secondary: bound.index != nil}
	if probe.secondary {
		probe.tableHeight = int64(db.lkpStoreScoped(scope.db, scope.table.Name).Height())
	}
	return probe
}

func (p probePopulation) repeat(inner estimatedPlan, calls int64) estimatedPlan {
	if p.calls == 0 {
		inner.root = repeatPlanEstimate(inner.root, calls)
		for i := range inner.nodes {
			inner.nodes[i] = repeatPlanEstimate(inner.nodes[i], calls)
		}
		return inner
	}
	reads, rows := p.reads, p.rows
	if calls != p.calls {
		reads = ceilEstimateMulDiv(reads, calls, p.calls)
		rows = ceilEstimateMulDiv(rows, calls, p.calls)
	}
	unit := inner.root.units
	perCall := unit[estimatorUnitStorageRowRead]
	root := repeatPlanEstimate(inner.root, calls)
	root.rows, root.logicalRows = rows, rows
	root.units[estimatorUnitStorageRowRead] = reads
	root.units[estimatorUnitOperatorEval] = satEstimateMul(p.filterNodes, reads)
	if p.secondary && unit[estimatorUnitIndexCover] != 0 {
		root.units[estimatorUnitIndexCover] = reads
	} else if p.secondary {
		accessPages := unit[estimatorUnitPageRead] - satEstimateMul(perCall, p.tableHeight)
		root.units[estimatorUnitPageRead] = satEstimateAdd(satEstimateMul(accessPages, calls), satEstimateMul(reads, p.tableHeight))
		root.units[estimatorUnitIndexFetch] = reads
	}
	inner.root = root
	if len(inner.nodes) != 0 {
		inner.nodes[0] = root
	}
	return inner
}

func addProbeFloor(root *planEstimate, inner planEstimate, calls int64) {
	unit := estimatorUnitIndexFetch
	if inner.units[estimatorUnitIndexCover] > 0 {
		unit = estimatorUnitIndexCover
	}
	addPlanUnit(root, unit, max(0, calls-inner.units[unit]))
}

func (db *engine) estimateJoinTree(sp *selectPlan, n int, ctx *estimateCTECtx) estimatedPlan {
	if len(sp.phys.relationOrder) == len(sp.rels) && len(sp.phys.joinSteps)+1 == len(sp.rels) {
		return db.estimateNWayJoinTree(sp, n, ctx)
	}
	if n == 2 && (len(sp.phys.relationOrder) == 2 || sp.phys.hashJoin != nil) {
		return db.estimateTwoRelationJoin(sp, ctx)
	}
	if n == 1 {
		return db.estimateRelation(sp, 0, ctx)
	}
	left := db.estimateJoinTree(sp, n-1, ctx)
	right := db.estimateRelation(sp, n-1, ctx)
	rightPerCallLogical := right.root.logicalRows
	largerInput := max(left.root.rows, right.root.rows)
	boundByOuter := n-1 < len(sp.phys.relINLBounds) && sp.phys.relINLBounds[n-1] != nil
	if boundByOuter || sp.rels[n-1].lateral {
		probe := db.estimateProbePopulation(sp, n-1, left.root.rows, right.root)
		right = probe.repeat(right, left.root.rows)
	}
	physicalPairs := satEstimateMul(left.root.rows, right.root.rows)
	if boundByOuter || sp.rels[n-1].lateral {
		physicalPairs = right.root.rows
	}
	logicalPairs := satEstimateMul(left.root.logicalRows, rightPerCallLogical)
	if boundByOuter {
		// The join equality has already been applied by the repeated inner access bound.
		logicalPairs = physicalPairs
	}
	join := sp.joins[n-2]
	on := sp.joinOn(n - 2)
	rows, logicalRows := db.joinEstimatedRows(sp, join.kind, on, physicalPairs, logicalPairs, left.root.rows, right.root.rows, largerInput, boundByOuter)
	root := addPlanEstimates(left.root, right.root)
	root.rows, root.logicalRows = rows, logicalRows
	invocations := physicalPairs
	if !boundByOuter {
		addPlanUnit(&root, estimatorUnitNestedPair, invocations)
	}
	addPlanUnit(&root, estimatorUnitOperatorEval, satEstimateMul(estimatorOperatorNodes(on), invocations))
	db.addExpressionSubqueries(&root, on, invocations, ctx)
	return parentEstimatedPlan(root, left, right)
}

func (db *engine) estimateNWayJoinTree(sp *selectPlan, n int, ctx *estimateCTECtx) estimatedPlan {
	if n == 1 {
		return db.estimateRelation(sp, sp.phys.relationOrder[0], ctx)
	}
	outer := db.estimateNWayJoinTree(sp, n-1, ctx)
	inner := db.estimateRelation(sp, sp.phys.relationOrder[n-1], ctx)
	return db.estimateNWayJoinStep(sp, n, ctx, outer, inner)
}

func (db *engine) estimateNWayJoinStep(sp *selectPlan, n int, ctx *estimateCTECtx, outer, innerPerCall estimatedPlan) estimatedPlan {
	innerOrdinal := sp.phys.relationOrder[n-1]
	boundByOuter := sp.phys.relINLBounds[innerOrdinal] != nil
	lateral := sp.rels[innerOrdinal].lateral
	probe := db.estimateProbePopulation(sp, innerOrdinal, outer.root.rows, innerPerCall.root)
	fullPairs := satEstimateMul(outer.root.rows, innerPerCall.root.rows)
	if probe.calls != 0 {
		fullPairs = probe.rows
	}
	fullLogicalRows := satEstimateMul(outer.root.logicalRows, innerPerCall.root.logicalRows)
	if boundByOuter {
		fullLogicalRows = fullPairs
	}
	step := sp.phys.joinSteps[n-2]
	fullRows := fullPairs
	if !boundByOuter {
		for _, onIndex := range step.onIndices {
			selectivity := db.estimateJoinSelectivity(sp, sp.joinOn(onIndex), max(outer.root.rows, innerPerCall.root.rows))
			fullRows = estimateSelectivity(selectivity, fullRows)
			fullLogicalRows = estimateSelectivity(selectivity, fullLogicalRows)
		}
	}
	if step.hashJoin != nil {
		fullRows, fullLogicalRows = db.capHashMatches(sp, n, step.hashJoin, outer.root, innerPerCall.root, fullRows, fullLogicalRows)
	}
	matches := fullRows
	stepKind := joinCross
	if len(step.onIndices) > 0 {
		stepKind = joinInner
	}
	for _, onIndex := range step.onIndices {
		if kind := sp.joins[onIndex].kind; kind == joinLeft || kind == joinRight || kind == joinFull {
			stepKind = kind
		}
	}
	if stepKind == joinLeft || stepKind == joinFull {
		if fullRows < outer.root.rows {
			fullRows = outer.root.rows
		}
		if fullLogicalRows < outer.root.logicalRows {
			fullLogicalRows = outer.root.logicalRows
		}
	}
	if stepKind == joinRight || stepKind == joinFull {
		if fullRows < innerPerCall.root.rows {
			fullRows = innerPerCall.root.rows
		}
		if fullLogicalRows < innerPerCall.root.logicalRows {
			fullLogicalRows = innerPerCall.root.logicalRows
		}
	}
	outerCalls, deliveredRows := outer.root.rows, fullRows
	if n == len(sp.rels) && sp.phys.joinPkOrdered && sp.limit != nil {
		target := *sp.limit
		if sp.offset != nil {
			target = satEstimateAdd(target, *sp.offset)
		}
		postFilterRows := fullRows
		if filter := sp.postJoinFilter(); filter != nil {
			postFilterRows = estimateSelectivity(db.estimatePredicateSelectivityWithStatistics(sp, filter), fullRows)
		}
		switch {
		case target == 0:
			outerCalls, deliveredRows = 0, 0
		case postFilterRows > target && fullRows > 0:
			outerCalls = ceilEstimateMulDiv(target, outer.root.rows, postFilterRows)
			if outerCalls > outer.root.rows {
				outerCalls = outer.root.rows
			}
			deliveredRows = ceilEstimateMulDiv(outerCalls, fullRows, outer.root.rows)
			if deliveredRows > fullRows {
				deliveredRows = fullRows
			}
		}
	}
	inner := innerPerCall
	visitedPairs := fullPairs
	if boundByOuter || lateral {
		inner = probe.repeat(inner, outerCalls)
		visitedPairs = inner.root.rows
	} else if outerCalls < outer.root.rows {
		visitedPairs = ceilEstimateMulDiv(outerCalls, fullPairs, outer.root.rows)
	}
	root := addPlanEstimates(outer.root, inner.root)
	if boundByOuter && outerCalls >= repeatedProbeThreshold {
		addProbeFloor(&root, inner.root, outerCalls)
	}
	root.rows, root.logicalRows = deliveredRows, fullLogicalRows
	invocations := visitedPairs
	if step.hashJoin != nil {
		// LEFT adds unmatched rows, while a streaming INNER prefix can stop early.
		invocations = min64(matches, deliveredRows)
		db.addHashJoinUnits(&root, sp, step.hashJoin, innerPerCall.root.rows, outerCalls, invocations)
	} else if !boundByOuter {
		addPlanUnit(&root, estimatorUnitNestedPair, invocations)
	}
	onNodes := int64(0)
	for _, onIndex := range step.onIndices {
		onNodes = satEstimateAdd(onNodes, estimatorOperatorNodes(sp.joinOn(onIndex)))
	}
	addPlanUnit(&root, estimatorUnitOperatorEval, satEstimateMul(onNodes, invocations))
	for _, onIndex := range step.onIndices {
		db.addExpressionSubqueries(&root, sp.joinOn(onIndex), invocations, ctx)
	}
	if len(outer.nodes) == 0 {
		// Join search only compares roots. The selected plan builds the EXPLAIN tree.
		return estimatedPlan{root: root}
	}
	return parentEstimatedPlan(root, outer, inner)
}

func (db *engine) estimateTwoRelationJoin(sp *selectPlan, ctx *estimateCTECtx) estimatedPlan {
	outerOrdinal := physicalRelOrdinal(sp, 0)
	innerOrdinal := physicalRelOrdinal(sp, 1)
	outer := db.estimateRelation(sp, outerOrdinal, ctx)
	innerPerCall := db.estimateRelation(sp, innerOrdinal, ctx)
	boundByOuter := sp.phys.relINLBounds[innerOrdinal] != nil

	fullPairs := satEstimateMul(outer.root.rows, innerPerCall.root.rows)
	fullLogicalPairs := satEstimateMul(outer.root.logicalRows, innerPerCall.root.logicalRows)
	probe := db.estimateProbePopulation(sp, innerOrdinal, outer.root.rows, innerPerCall.root)
	if probe.calls != 0 {
		fullPairs, fullLogicalPairs = probe.rows, probe.rows
	}
	join := sp.joins[0]
	on := sp.joinOn(0)
	fullRows, fullLogicalRows := db.joinEstimatedRows(
		sp, joinInner, on, fullPairs, fullLogicalPairs,
		outer.root.rows, innerPerCall.root.rows, max(outer.root.rows, innerPerCall.root.rows), boundByOuter,
	)

	if sp.phys.hashJoin != nil {
		fullRows, fullLogicalRows = db.capHashMatches(sp, 2, sp.phys.hashJoin, outer.root, innerPerCall.root, fullRows, fullLogicalRows)
	}
	matches := fullRows
	if join.kind == joinLeft {
		fullRows = max64(fullRows, outer.root.rows)
		fullLogicalRows = max64(fullLogicalRows, outer.root.logicalRows)
	}
	outerCalls := outer.root.rows
	deliveredRows := fullRows
	if sp.phys.joinPkOrdered && sp.limit != nil {
		target := *sp.limit
		if sp.offset != nil {
			target = satEstimateAdd(target, *sp.offset)
		}
		postFilterRows := fullRows
		if filter := sp.postJoinFilter(); filter != nil {
			postFilterRows = estimateSelectivity(db.estimatePredicateSelectivityWithStatistics(sp, filter), fullRows)
		}
		switch {
		case target == 0:
			outerCalls, deliveredRows = 0, 0
		case postFilterRows > target && fullRows > 0:
			outerCalls = ceilEstimateMulDiv(target, outer.root.rows, postFilterRows)
			if outerCalls > outer.root.rows {
				outerCalls = outer.root.rows
			}
			deliveredRows = ceilEstimateMulDiv(outerCalls, fullRows, outer.root.rows)
			if deliveredRows > fullRows {
				deliveredRows = fullRows
			}
		}
	}

	inner := innerPerCall
	visitedPairs := fullPairs
	if boundByOuter {
		inner = probe.repeat(inner, outerCalls)
		visitedPairs = inner.root.rows
	} else if outerCalls < outer.root.rows {
		visitedPairs = ceilEstimateMulDiv(outerCalls, fullPairs, outer.root.rows)
	}

	if sp.pullsProbeDriver() && outerCalls < outer.root.rows {
		outer.root.rows = outerCalls
		outer.root.units[estimatorUnitStorageRowRead] = outerCalls
		outer.nodes[0] = outer.root
	}
	root := addPlanEstimates(outer.root, inner.root)
	if boundByOuter && outerCalls >= repeatedProbeThreshold {
		addProbeFloor(&root, inner.root, outerCalls)
	}
	root.rows, root.logicalRows = deliveredRows, fullLogicalRows
	invocations := visitedPairs
	if sp.phys.hashJoin != nil {
		// LEFT adds unmatched rows, while a streaming INNER prefix can stop early.
		invocations = min64(matches, deliveredRows)
		db.addHashJoinUnits(&root, sp, sp.phys.hashJoin, innerPerCall.root.rows, outerCalls, invocations)
	} else if !boundByOuter {
		addPlanUnit(&root, estimatorUnitNestedPair, invocations)
	}
	addPlanUnit(&root, estimatorUnitOperatorEval, satEstimateMul(estimatorOperatorNodes(on), invocations))
	db.addExpressionSubqueries(&root, on, invocations, ctx)
	return parentEstimatedPlan(root, outer, inner)
}

// Count runs of the leading sort keys over the full qualifying population (estimator.md §7).
func (db *engine) estimateDistinctOnRows(sp *selectPlan, input int64) int64 {
	keys := sp.order[:sp.distinctOn]
	inputWidth := 0
	for _, r := range sp.rels {
		inputWidth += r.colCount
	}
	rows := input
	if maxRows := satEstimatePow(defaultDistinctValues, len(keys)); rows > maxRows {
		rows = maxRows
	}
	if !sp.isAgg {
		globals := make([]int, 0, len(keys))
		for _, k := range keys {
			if k.idx >= inputWidth {
				globals = nil
				break
			}
			globals = append(globals, k.idx)
		}
		if len(globals) > 0 {
			rows = db.estimateBuckets(sp, globals, input, -1)
		}
	}
	return rows
}

func (gb *ginBoundPlan) emptyContainment(filter *rExpr) bool {
	return gb.strategy == ginContains && gb.host == nil && !gb.jsonb &&
		len(gb.orArms) == 0 && len(gb.andCols) == 0 && filter != nil && filter.kind == reArrayFunc &&
		ginEmptyArrayOperand(ginBoundQuery(filter, gb))
}

// A known empty array makes containment true on every non-NULL array.
// A NULL parameter has no matches and must retain its cheap empty bound.
func ginEmptyArrayOperand(q *rExpr) bool {
	if q == nil {
		return false
	}
	switch q.kind {
	case reConstArray:
		return len(q.literal.arrayVal().Elements) == 0
	case reArray:
		return !q.nested && len(q.sargs) == 0
	case reParam:
		v, ok := q.plan.boundValue(q.index)
		return ok && v.kind == ValArray && len(v.arrayVal().Elements) == 0
	}
	return false
}

// estimateCoveringGin prices only complete streaming candidates. A key
// satisfies the entire filter, so the scan pays the full posting gather
// and the keys actually pulled, with no table lookups (estimator.md §8.1).
func (db *engine) estimateCoveringGin(sp *selectPlan) (planEstimate, bool) {
	if len(sp.phys.relBounds) != 1 || sp.phys.relBounds[0] == nil || sp.filter == nil {
		return planEstimate{}, false
	}
	bound := sp.phys.relBounds[0]
	gb := bound.gin
	if gb == nil || !streamingScanEligible(sp) || sp.whereContradiction() {
		return planEstimate{}, false
	}
	rel, ok := db.planRelScope(sp.rels[0])
	q := ginBoundQuery(sp.filter, gb)
	if !ok || !ginIntegerCover(sp, rel.table, gb, q, nil) {
		return planEstimate{}, false
	}
	if gb.strategy == ginContains {
		// Empty containment falls back to a table scan. Read a whole
		// array binding here, never the values of constructor elements.
		if n, known := estimatorKnownArrayLen(q); !known || n == 0 {
			return planEstimate{}, false
		}
	}
	work, ok := db.ginCandidateTermEstimate(bound, sp.filter, rel)
	if !ok {
		store := db.lkpStoreScoped(rel.db, rel.table.Name)
		if store == nil {
			return planEstimate{}, false
		}
		rows, _ := store.Count()
		sel := gb.structuralSelectivity()
		work.rows = estimateSelectivity(sel, rows)
		work.entries = work.rows
		work.pages = db.ginStructuralPages(gb, sel, rel, int64(store.NodeCount()), int64(store.Height()))
	}
	scan := planEstimate{rows: work.rows, logicalRows: work.rows}
	if sp.limit != nil {
		target := *sp.limit
		if target > 0 && sp.offset != nil {
			target = satEstimateAdd(target, *sp.offset)
		}
		scan.rows = min64(scan.rows, target)
	}
	scan.units[estimatorUnitPageRead] = work.pages
	scan.units[estimatorUnitGinEntry] = work.entries
	scan.units[estimatorUnitStorageRowRead] = scan.rows
	return scan, true
}

func (db *engine) estimateSelectPlan(sp *selectPlan, ctx *estimateCTECtx) estimatedPlan {
	return db.estimateSelectPipeline(sp, ctx, nil, nil)
}

// Only a trial within this single-relation search can supply its inventory.
// Ordinary estimates (including nested plans and profiles) start fresh.
func (db *engine) estimateSelectPipeline(sp *selectPlan, ctx *estimateCTECtx, inventory *scanInventory, access *candidateEstimate) estimatedPlan {
	var plan estimatedPlan
	ginScan, covered := db.estimateCoveringGin(sp)
	if covered {
		plan = leafEstimatedPlan(ginScan)
	} else if access != nil && sp.pushdown == nil {
		bound := sp.phys.relBounds[0]
		scan := access.scanEstimate(bound, inventory.population, db.coversIndexRead(sp, 0, bound))
		if bound == nil && sp.phys.indexOrder != nil {
			db.priceIndexOrder(&scan, sp)
		}
		plan = leafEstimatedPlan(scan)
	} else if len(sp.rels) == 0 {
		// One virtual row, unless a WHERE contradiction removes it (planner.md §3.1).
		rows := int64(1)
		if sp.whereContradiction() {
			rows = 0
		}
		plan = leafEstimatedPlan(planEstimate{rows: rows, logicalRows: rows})
	} else {
		plan = db.estimateJoinTree(sp, len(sp.rels), ctx)
	}
	streamedGroups := int64(-1)
	var existence *orderedExistenceEstimate
	if !covered && sp.limit != nil && !sp.distinct && (streamingScanEligible(sp) || sp.phys.indexOrder != nil || sp.phys.nearest != nil || db.windowTopNEligible(sp)) {
		target := *sp.limit
		if sp.offset != nil {
			target = satEstimateAdd(target, *sp.offset)
		}
		cap := target
		var selectivity selectivityExpr
		if len(sp.phys.existence) != 0 && plan.root.rows == plan.root.logicalRows {
			existence = db.estimateOrderedExistence(sp, plan.root.rows, target)
		}
		if sp.filter != nil && existence == nil {
			if inventory != nil && inventory.filter == sp.filter {
				selectivity = inventory.selectivity
			} else {
				selectivity = db.estimatePredicateSelectivityWithStatistics(sp, sp.filter)
			}
		}
		if sp.distinctOn > 0 {
			// One survivor starts the last run. Earlier runs consume their average length.
			if *sp.limit == 0 {
				target = 0
			}
			survivors := plan.root.rows
			if sp.filter != nil {
				survivors = min64(survivors, estimateSelectivity(selectivity, plan.root.logicalRows))
			}
			groups := db.estimateDistinctOnRows(sp, survivors)
			streamedGroups = min64(groups, target)
			switch {
			case target == 0:
				cap = 0
			case target > groups:
				cap = plan.root.rows
			default:
				cap = satEstimateAdd(1, ceilEstimateMulDiv(target-1, survivors, groups))
			}
		}
		if existence != nil {
			cap = existence.read
		} else if sp.filter != nil {
			cap = requiredEstimateInput(selectivity, cap, plan.root.rows, plan.root.logicalRows)
		}
		db.capStreamingScanEstimate(&plan, sp, cap)
		if sp.phys.nearest != nil {
			addEstimatedRoot(&plan, estimatorUnitIndexFetch, plan.root.rows)
			addEstimatedRoot(&plan, estimatorUnitOperatorEval, satEstimateMul(sumExprNodes(sp.orderExprs), plan.root.rows))
		}
	}
	if sp.limit != nil && hostSetStreamEligible(sp) && !sp.whereContradiction() {
		// A streamed set-returning host call stops pulling at the LIMIT window (host_srf.go).
		target := *sp.limit
		if sp.offset != nil {
			target = satEstimateAdd(target, *sp.offset)
		}
		cap := target
		if sp.filter != nil {
			cap = requiredEstimateInput(db.estimatePredicateSelectivityWithStatistics(sp, sp.filter), target, plan.root.rows, plan.root.logicalRows)
		}
		capHostSetEstimate(&plan, sp, cap)
	}

	// The exact index interval proves the WHERE. Keep the Filter node and
	// its cardinality, with no residual work.
	var exact *indexBoundPlan
	if len(sp.phys.relBounds) == 1 && sp.phys.relBounds[0] != nil {
		exact = sp.phys.relBounds[0].index
	}
	if covered {
		plan = wrapEstimatedPlan(plan, ginScan.rows, ginScan.logicalRows, [estimatorUnitCount]int64{})
	} else if filter := sp.postJoinFilter(); filter != nil {
		inputRows := plan.root.rows
		if existence != nil {
			f := existence.filter
			plan = wrapEstimatedPlan(plan, f.rows, f.logicalRows, f.units)
		} else {
			var selectivity selectivityExpr
			var nodes int64
			if inventory != nil && inventory.filter == filter {
				selectivity, nodes = inventory.selectivity, inventory.filterNodes
			} else {
				selectivity = db.estimatePredicateSelectivityWithStatistics(sp, filter)
				nodes = estimatorOperatorNodes(filter)
			}
			logicalRows := estimateSelectivity(selectivity, plan.root.logicalRows)
			var local [estimatorUnitCount]int64
			if exact == nil || (!exact.countOnly && exact.foldColumn == nil) {
				local[estimatorUnitOperatorEval] = satEstimateMul(nodes, inputRows)
				local[estimatorUnitValueBlock] = db.estimateTraversal(sp, filter, inputRows)
			}
			plan = wrapEstimatedPlan(plan, min(logicalRows, inputRows), logicalRows, local)
			db.addExpressionSubqueries(&plan.root, filter, inputRows, ctx)
			plan.nodes[0] = plan.root
		}
	}

	if sp.isAgg {
		inputRows := plan.root.rows
		var rows int64
		var local [estimatorUnitCount]int64
		conditional, survivors := db.conditionalGroups(sp, inputRows)
		for _, set := range sp.groupSets {
			keys := set.keyCols
			if len(sp.groupSets) == 1 {
				keys = db.independentGroupKeys(sp)
			}
			groups := conditional
			if groups < 0 {
				groups = db.estimateBuckets(sp, keys, inputRows, -1)
			}
			rows = satEstimateAdd(rows, groups)
			if len(keys) > 0 {
				local[estimatorUnitStateEntry] = satEstimateAdd(local[estimatorUnitStateEntry], groups)
			}
			for _, k := range set.keyCols {
				local[estimatorUnitHashKey] = satEstimateAdd(local[estimatorUnitHashKey], db.estimatePayload(sp, k, inputRows, estimatorUnitHashKey))
			}
			for _, agg := range sp.aggSpecs {
				if !agg.distinct {
					continue
				}
				entries := min(inputRows, satEstimateMul(groups, defaultDistinctValues))
				if a := agg.operand; a != nil && a.kind == reColumn {
					entries = db.estimateBuckets(sp, append(slices.Clone(keys), a.index), inputRows, a.index)
					local[estimatorUnitHashKey] = satEstimateAdd(local[estimatorUnitHashKey], db.estimatePayload(sp, a.index, inputRows, estimatorUnitHashKey))
				}
				local[estimatorUnitStateEntry] = satEstimateAdd(local[estimatorUnitStateEntry], entries)
			}
		}
		groupRows := rows
		logicalRows := rows

		local[estimatorUnitOperatorEval] = satEstimateMul(sumExprNodes(sp.groupExprs), inputRows)
		for _, agg := range sp.aggSpecs {
			local[estimatorUnitValueBlock] = satEstimateAdd(local[estimatorUnitValueBlock], db.estimateAggregateTraversal(sp, agg.operand, inputRows))
			local[estimatorUnitValueBlock] = satEstimateAdd(local[estimatorUnitValueBlock], db.estimateTraversal(sp, agg.filter, inputRows))
			nodes := estimatorOperatorNodes(agg.operand) + estimatorOperatorNodes(agg.filter)
			if agg.hypo != nil {
				nodes = satEstimateAdd(nodes, sumExprNodes(agg.hypo.keys))
			}
			if agg.order != nil {
				nodes = satEstimateAdd(nodes, sumExprNodes(agg.order.keys))
			}
			local[estimatorUnitOperatorEval] = satEstimateAdd(local[estimatorUnitOperatorEval], satEstimateMul(nodes, inputRows))
			local[estimatorUnitOperatorEval] = satEstimateAdd(local[estimatorUnitOperatorEval], satEstimateMul(estimatorOperatorNodes(agg.osaFrac), rows))
			local[estimatorUnitOperatorEval] = satEstimateAdd(local[estimatorUnitOperatorEval], satEstimateMul(sumExprNodes(agg.direct), rows))
		}
		visits := inputRows
		if len(sp.phys.relBounds) == 1 {
			if b := sp.phys.relBounds[0]; b != nil && b.index != nil && b.index.countOnly {
				visits = satEstimateAdd(visits, 31) / 32
			}
		}
		local[estimatorUnitAggregateAccumulate] = satEstimateMul(visits, int64(len(sp.aggSpecs)))
		if sp.having != nil {
			local[estimatorUnitOperatorEval] = satEstimateAdd(local[estimatorUnitOperatorEval], satEstimateMul(estimatorOperatorNodes(sp.having), rows))
			if survivors >= 0 {
				rows = survivors
			} else {
				rows = estimateSelectivity(predicateSelectivity(sp.having), rows)
			}
			logicalRows = rows
		}
		plan = wrapEstimatedPlan(plan, rows, logicalRows, local)
		db.addExpressionListSubqueries(&plan.root, sp.groupExprs, inputRows, ctx)
		for _, agg := range sp.aggSpecs {
			db.addExpressionSubqueries(&plan.root, agg.operand, inputRows, ctx)
			db.addExpressionSubqueries(&plan.root, agg.filter, inputRows, ctx)
			if agg.hypo != nil {
				db.addExpressionListSubqueries(&plan.root, agg.hypo.keys, inputRows, ctx)
			}
			if agg.order != nil {
				db.addExpressionListSubqueries(&plan.root, agg.order.keys, inputRows, ctx)
			}
			db.addExpressionSubqueries(&plan.root, agg.osaFrac, groupRows, ctx)
			db.addExpressionListSubqueries(&plan.root, agg.direct, groupRows, ctx)
		}
		db.addExpressionSubqueries(&plan.root, sp.having, groupRows, ctx)
		plan.nodes[0] = plan.root
	}

	if sp.hasWindow {
		rows := plan.root.rows
		var local [estimatorUnitCount]int64
		nodes := sumExprNodes(sp.windowKeys)
		for _, spec := range sp.windowSpecs {
			nodes = satEstimateAdd(nodes, sumExprNodes(spec.args))
			nodes = satEstimateAdd(nodes, estimatorOperatorNodes(spec.filter))
			if spec.host != nil {
				// A host window function charges its declared cost per row, counted as operator_eval
				// as a host call's cost is (host_window.go).
				nodes = satEstimateAdd(nodes, spec.host.hostCost)
			}
		}
		local[estimatorUnitOperatorEval] = satEstimateMul(nodes, rows)
		local[estimatorUnitWindowResult] = satEstimateMul(rows, int64(len(sp.windowSpecs)))
		plan = wrapEstimatedPlan(plan, rows, plan.root.logicalRows, local)
		db.addExpressionListSubqueries(&plan.root, sp.windowKeys, rows, ctx)
		for _, spec := range sp.windowSpecs {
			db.addExpressionListSubqueries(&plan.root, spec.args, rows, ctx)
			db.addExpressionSubqueries(&plan.root, spec.filter, rows, ctx)
		}
		plan.nodes[0] = plan.root
	}

	distinctInputRows := int64(-1)
	if sp.distinct {
		distinctInputRows = plan.root.rows
		rows := plan.root.rows
		globals := make([]int, 0, len(sp.projections))
		for _, projection := range sp.projections {
			if projection.kind != reColumn {
				globals = nil
				break
			}
			globals = append(globals, projection.index)
		}
		if len(globals) > 0 && !sp.isAgg {
			rows = db.estimateBuckets(sp, globals, rows, -1)
		} else {
			maxRows := satEstimatePow(defaultDistinctValues, len(sp.projections))
			if rows > maxRows {
				rows = maxRows
			}
		}
		local := [estimatorUnitCount]int64{estimatorUnitStateEntry: rows}
		if !sp.isAgg {
			for _, k := range globals {
				local[estimatorUnitHashKey] = satEstimateAdd(local[estimatorUnitHashKey], db.estimatePayload(sp, k, distinctInputRows, estimatorUnitHashKey))
			}
		}
		plan = wrapEstimatedPlan(plan, rows, rows, local)
	}

	orderElided := sp.phys.pkOrdered || sp.phys.indexOrder != nil || sp.phys.nearest != nil || sp.phys.joinPkOrdered
	if len(sp.order) > 0 && !orderElided {
		var local [estimatorUnitCount]int64
		local[estimatorUnitOrderWork] = satEstimateMul(orderUnits(sp), plan.root.rows)
		if !sp.isAgg {
			for _, k := range sp.order {
				if k.collation == nil {
					local[estimatorUnitSortKey] = satEstimateAdd(local[estimatorUnitSortKey], db.estimatePayload(sp, k.idx, plan.root.rows, estimatorUnitSortKey))
				}
			}
		}
		local[estimatorUnitOperatorEval] = satEstimateMul(sumExprNodes(sp.orderExprs), plan.root.rows)
		plan = wrapEstimatedPlan(plan, plan.root.rows, plan.root.logicalRows, local)
		db.addExpressionListSubqueries(&plan.root, sp.orderExprs, plan.root.rows, ctx)
		plan.nodes[0] = plan.root
	}

	if sp.distinctOn > 0 {
		rows := streamedGroups
		if rows < 0 {
			rows = db.estimateDistinctOnRows(sp, plan.root.rows)
		}
		plan = wrapEstimatedPlan(plan, rows, rows, [estimatorUnitCount]int64{})
	}

	if sp.limit != nil || sp.offset != nil {
		rows := windowRows(plan.root.rows, sp.limit, sp.offset)
		plan = wrapEstimatedPlan(plan, rows, rows, [estimatorUnitCount]int64{})
	}

	projectionRows := plan.root.rows
	if distinctInputRows >= 0 {
		projectionRows = distinctInputRows
	}
	addEstimatedRoot(&plan, estimatorUnitOperatorEval, satEstimateMul(sumExprNodes(sp.projections), projectionRows))
	if !sp.isAgg {
		for _, p := range sp.projections {
			addEstimatedRoot(&plan, estimatorUnitValueBlock, db.estimateTraversal(sp, p, projectionRows))
		}
	}
	db.addExpressionListSubqueries(&plan.root, sp.projections, projectionRows, ctx)
	addEstimatedRoot(&plan, estimatorUnitRowProduced, plan.root.rows)
	plan.nodes[0] = plan.root
	return plan
}

func (db *engine) estimateValuesPlan(vp *valuesPlan, ctx *estimateCTECtx) estimatedPlan {
	rows := int64(len(vp.rows))
	e := planEstimate{rows: rows, logicalRows: rows}
	for _, row := range vp.rows {
		addPlanUnit(&e, estimatorUnitOperatorEval, sumExprNodes(row))
		db.addExpressionListSubqueries(&e, row, 1, ctx)
	}
	addPlanUnit(&e, estimatorUnitRowProduced, rows)
	return leafEstimatedPlan(e)
}

func (db *engine) estimateSetOpPlan(sop *setOpPlan, ctx *estimateCTECtx) estimatedPlan {
	lhs := db.estimateQueryPlan(sop.lhs, ctx)
	rhs := db.estimateQueryPlan(sop.rhs, ctx)
	combined := satEstimateAdd(lhs.root.rows, rhs.root.rows)
	rows := combined
	if !sop.all {
		switch sop.op {
		case setOpUnion:
			maxRows := satEstimatePow(defaultDistinctValues, len(sop.columnTypes))
			if rows > maxRows {
				rows = maxRows
			}
		case setOpIntersect:
			rows = lhs.root.rows
			if rhs.root.rows < rows {
				rows = rhs.root.rows
			}
			rows = scaleEstimateCeil(rows, selectivityOpaque)
		case setOpExcept:
			rows = scaleEstimateCeil(lhs.root.rows, selectivityOpaque)
		}
	}
	root := addPlanEstimates(lhs.root, rhs.root)
	root.rows, root.logicalRows = rows, rows
	plan := parentEstimatedPlan(root, lhs, rhs)
	if len(sop.order) > 0 {
		plan = wrapEstimatedPlan(plan, plan.root.rows, plan.root.logicalRows, [estimatorUnitCount]int64{})
	}
	if sop.limit != nil || sop.offset != nil {
		rows = windowRows(plan.root.rows, sop.limit, sop.offset)
		plan = wrapEstimatedPlan(plan, rows, rows, [estimatorUnitCount]int64{})
	}
	return plan
}

func (db *engine) estimateWithPlan(wp *withPlan, inherited *estimateCTECtx, native bool) estimatedPlan {
	ctx := &estimateCTECtx{base: wp.inheritedLen}
	if inherited != nil {
		ctx.base = min(inherited.base, wp.inheritedLen)
		count := wp.inheritedLen - ctx.base
		if count > len(inherited.bodies) {
			panic("invalid inherited CTE estimate prefix")
		}
		ctx.modes = append(ctx.modes, inherited.modes[:count]...)
		ctx.bodies = append(ctx.bodies, inherited.bodies[:count]...)
	}
	localBase := len(ctx.bodies)
	ctx.modes = append(ctx.modes, wp.modes...)
	ctx.bodies = append(ctx.bodies, make([]estimatedPlan, len(wp.bindings))...)
	definitionNodes := make([]planEstimate, 0)
	var bindingContribution planEstimate
	for i, binding := range wp.bindings {
		body := estimatedPlan{root: planEstimate{}, nodes: []planEstimate{{}}}
		// Native execution can keep only metadata at an expanded definition.
		// Its physical producer is estimated at the reference.
		if !binding.isDml() && !(native && binding.expanded) {
			body = db.estimateQueryPlan(binding.plan, ctx)
		}
		ctx.bodies[localBase+i] = body
		mode := cteInline
		if i < len(wp.modes) {
			mode = wp.modes[i]
		}
		cteEstimate := planEstimate{rows: body.root.rows, logicalRows: body.root.rows}
		if mode == cteMaterialize && binding.refs > 0 {
			cteEstimate = body.root
			bindingContribution = addPlanEstimates(bindingContribution, body.root)
		}
		definitionNodes = append(definitionNodes, cteEstimate)
		// A body planned at its reference is estimated there (planner.md §3.4).
		if !binding.isDml() && !binding.expanded {
			definitionNodes = append(definitionNodes, body.nodes...)
		}
	}
	body := db.estimateQueryPlan(wp.body, ctx)
	root := addPlanEstimates(bindingContribution, body.root)
	root.rows, root.logicalRows = body.root.rows, body.root.logicalRows
	nodes := []planEstimate{root}
	nodes = append(nodes, definitionNodes...)
	nodes = append(nodes, body.nodes...)
	return estimatedPlan{root: root, nodes: nodes}
}

func (db *engine) estimateQueryPlan(qp queryPlan, ctx *estimateCTECtx) estimatedPlan {
	switch {
	case qp.sel != nil:
		return db.estimateSelectPlan(qp.sel, ctx)
	case qp.setop != nil:
		return db.estimateSetOpPlan(qp.setop, ctx)
	case qp.values != nil:
		return db.estimateValuesPlan(qp.values, ctx)
	case qp.with != nil:
		return db.estimateWithPlan(qp.with, ctx, false)
	default:
		return leafEstimatedPlan(planEstimate{})
	}
}

func (db *engine) estimateMutationScan(table *catTable, dbScope *string, filter *rExpr, ctx *estimateCTECtx) estimatedPlan {
	rel := scopeRel{label: table.Name, table: table, offset: 0, db: dbScope}
	contradiction := whereContradicts(filter)
	bound := db.planMutationScan(dbScope, table, filter, contradiction).bound
	scan := leafEstimatedPlan(db.estimateSelectedScan(rel, bound, filter))
	if contradiction {
		// A WHERE contradiction reads no relation (planner.md §3.1): the target scan estimates zero,
		// so the Filter above it runs over no row and only its uncorrelated subqueries remain.
		scan = leafEstimatedPlan(planEstimate{})
	}
	if filter == nil {
		return scan
	}
	logicalRows := estimateSelectivity(predicateSelectivity(filter), scan.root.logicalRows)
	rows := logicalRows
	if rows > scan.root.rows {
		rows = scan.root.rows
	}
	var local [estimatorUnitCount]int64
	local[estimatorUnitOperatorEval] = satEstimateMul(estimatorOperatorNodes(filter), scan.root.rows)
	plan := wrapEstimatedPlan(scan, rows, logicalRows, local)
	db.addExpressionSubqueries(&plan.root, filter, scan.root.rows, ctx)
	plan.nodes[0] = plan.root
	return plan
}

// estimateMerge estimates a MERGE (spec/design/estimator.md §9.4): the source plan; the target probe —
// the UPDATE/DELETE scan estimate of the join condition, its join-condition filter included — repeated
// once per estimated source row, as an index-nested-loop inner; and the full target scan of NOT
// MATCHED BY SOURCE. The matching loop delivers the repeated probe's matched rows; the Merge root sums
// its children and estimates one action per source row plus one per scanned not-matched-by-source
// row.
func (db *engine) estimateMerge(m *mergeStmt, visible []*cteBinding, ctx *estimateCTECtx) (estimatedPlan, error) {
	m, mv, err := db.mergeTarget(m)
	if err != nil {
		return estimatedPlan{}, err
	}
	table := db.mergeTable(m)
	plan, err := db.planMergeDetached(m, table, mv, visible, db.newParamTypes())
	if err != nil {
		return estimatedPlan{}, err
	}
	source := db.estimateQueryPlan(plan.source, ctx)
	sourceRows := source.root.rows
	nested, hashed := db.estimateMergeLoop(table, m.DB, source, plan.on, plan.probe, plan.hash, ctx)
	matching := nested
	if plan.hash != nil && hashed != nil {
		matching = *hashed
	}
	root := matching.root
	root.rows, root.logicalRows = sourceRows, sourceRows
	if plan.hasBySource() {
		full := db.estimateMutationScan(table, m.DB, plan.targetFilter, ctx)
		root = addPlanEstimates(root, full.root)
		root.rows = satEstimateAdd(sourceRows, full.root.rows)
		root.logicalRows = root.rows
		addPlanUnit(&root, estimatorUnitRowWrite, root.rows)
		return parentEstimatedPlan(root, matching, full), nil
	}
	addPlanUnit(&root, estimatorUnitRowWrite, root.rows)
	return parentEstimatedPlan(root, matching), nil
}

// estimateMergeLoop returns the MERGE matching loop's two estimates (estimator.md §9.4) over the
// source estimate: the nested loop — the probe P (the selected scan with the complete join condition
// as its WHERE) repeated per source row — and, given hash keys, the hash join — one full scan plus the
// hash build over its rows, the probe per source row and per matched pair, and the join condition per
// matched pair (nil without keys). Each is the loop node over [source, scan].
func (db *engine) estimateMergeLoop(table *catTable, dbScope *string, source estimatedPlan, on, probe *rExpr, hash *hashJoinPlan, ctx *estimateCTECtx) (estimatedPlan, *estimatedPlan) {
	sourceRows := source.root.rows
	per := db.estimateMutationScan(table, dbScope, probe, ctx)
	probes := repeatPlanEstimate(per.root, sourceRows)
	probeScan := leafEstimatedPlan(repeatPlanEstimate(per.nodes[1], sourceRows))
	loopRoot := addPlanEstimates(source.root, probes)
	loopRoot.rows, loopRoot.logicalRows = probes.rows, probes.logicalRows
	nested := parentEstimatedPlan(loopRoot, source, probeScan)
	if hash == nil {
		return nested, nil
	}
	rel := scopeRel{label: table.Name, table: table, offset: 0, db: dbScope}
	// Each key's width is its target column's: the type's fixed width, else the column's analyzed
	// average width, else the default variable-width key (§8.4).
	var work, framedBytes int64
	for _, key := range hash.keys {
		var w int64
		if pw := key.ty.peelWidth(); pw > 0 {
			w = int64(pw)
		} else if statistics := db.currentColumnStatistics(rel, key.right); statistics != nil && statistics.averageWidth != nil {
			w = max64(1, *statistics.averageWidth)
		} else {
			w = max64(1, defaultVariableKeyBytes)
		}
		work = satEstimateAdd(work, hashJoinWork(w))
		framedBytes = satEstimateAdd(framedBytes, satEstimateAdd(4, w))
	}
	scan := per.nodes[1]
	matched := probes.rows
	root := addPlanEstimates(source.root, scan)
	addPlanUnit(&root, estimatorUnitHashBuild, satEstimateMul(scan.rows, work))
	addPlanUnit(&root, estimatorUnitHashProbe, satEstimateAdd(satEstimateMul(sourceRows, work), satEstimateMul(matched, hashJoinWork(framedBytes))))
	addPlanUnit(&root, estimatorUnitOperatorEval, satEstimateMul(estimatorOperatorNodes(on), matched))
	root.rows, root.logicalRows = matched, probes.logicalRows
	hashed := parentEstimatedPlan(root, source, leafEstimatedPlan(scan))
	return nested, &hashed
}

// estimateExplain builds the pre-order estimate stream consumed by the hand-written EXPLAIN
// renderer. Planning is deliberately unmetered; the renderer independently walks the same selected
// plan, and a shape mismatch is an internal bug caught by the shared corpus.
func (db *engine) estimateExplain(inner *statement) ([]planEstimate, error) {
	if inner.With != nil && withHasDml(inner.With) {
		return db.estimateExplainWithDml(inner.With)
	}
	return db.estimateExplainScoped(inner, nil, nil)
}

func (db *engine) estimateExplainScoped(inner *statement, bindings []*cteBinding, ctx *estimateCTECtx) ([]planEstimate, error) {
	switch {
	case inner.Insert != nil:
		// A write through an updatable view estimates its base-table statement (views.md §15.5).
		ins, _, err := db.rewriteInsertTarget(inner.Insert)
		if err != nil {
			return nil, err
		}
		if _, ok := db.lkpTableScoped(ins.DB, ins.Table); !ok {
			return nil, newError(UndefinedTable, "table does not exist: "+ins.Table).withPosition(int32(ins.TablePos))
		}
		var source estimatedPlan
		if ins.Query != nil {
			plan, err := db.planQuery(*ins.Query, nil, bindings, db.newParamTypes())
			if err != nil {
				return nil, err
			}
			source = db.estimateQueryPlan(plan, ctx)
		} else {
			rows := int64(len(ins.Rows))
			source = leafEstimatedPlan(planEstimate{rows: rows, logicalRows: rows})
		}
		root := source.root
		addPlanUnit(&root, estimatorUnitRowWrite, root.rows)
		return parentEstimatedPlan(root, source).nodes, nil
	case inner.Update != nil:
		upd, vw, err := db.rewriteUpdateTarget(inner.Update)
		if err != nil {
			return nil, err
		}
		table, ok := db.lkpTableScoped(upd.DB, upd.Table)
		if !ok {
			return nil, newError(UndefinedTable, "table does not exist: "+upd.Table).withPosition(int32(upd.TablePos))
		}
		filter, _, err := db.explainUpdateTarget(table, upd, bindings, vw)
		if err != nil {
			return nil, err
		}
		scan := db.estimateMutationScan(table, upd.DB, filter, ctx)
		root := scan.root
		addPlanUnit(&root, estimatorUnitRowWrite, root.rows)
		return parentEstimatedPlan(root, scan).nodes, nil
	case inner.Merge != nil:
		plan, err := db.estimateMerge(inner.Merge, bindings, ctx)
		if err != nil {
			return nil, err
		}
		return plan.nodes, nil
	case inner.Delete != nil:
		del, vw, err := db.rewriteDeleteTarget(inner.Delete)
		if err != nil {
			return nil, err
		}
		table, ok := db.lkpTableScoped(del.DB, del.Table)
		if !ok {
			return nil, newError(UndefinedTable, "table does not exist: "+del.Table).withPosition(int32(del.TablePos))
		}
		filter, _, err := db.explainDeleteTarget(table, del, bindings, vw)
		if err != nil {
			return nil, err
		}
		scan := db.estimateMutationScan(table, del.DB, filter, ctx)
		root := scan.root
		addPlanUnit(&root, estimatorUnitRowWrite, root.rows)
		return parentEstimatedPlan(root, scan).nodes, nil
	default:
		plan, err := db.planExplainInner(inner)
		if err != nil {
			return nil, err
		}
		return db.estimateQueryPlan(plan, nil).nodes, nil
	}
}

func (db *engine) estimateExplainWithDml(wq *withQuery) ([]planEstimate, error) {
	wp, err := db.planExplainWithDml(wq, db.newParamTypes())
	if err != nil {
		return nil, err
	}
	ctx := &estimateCTECtx{modes: wp.modes, bodies: make([]estimatedPlan, len(wp.bindings))}
	definitionNodes := make([]planEstimate, 0)
	var contribution planEstimate
	for i, binding := range wp.bindings {
		var body estimatedPlan
		if binding.isDml() {
			stmt := statement{Insert: binding.dm.insert, Update: binding.dm.update, Delete: binding.dm.delete, Merge: binding.dm.merge}
			nodes, err := db.estimateExplainScoped(&stmt, wp.bindings[:i], ctx)
			if err != nil {
				return nil, err
			}
			body = estimatedPlan{root: nodes[0], nodes: nodes}
		} else {
			body = db.estimateQueryPlan(binding.plan, ctx)
		}
		ctx.bodies[i] = body
		cteEstimate := planEstimate{rows: body.root.rows, logicalRows: body.root.logicalRows}
		if binding.isDml() || wp.modes[i] == cteMaterialize && binding.refs > 0 {
			cteEstimate = body.root
			contribution = addPlanEstimates(contribution, body.root)
		}
		definitionNodes = append(definitionNodes, cteEstimate)
		if !binding.atReference {
			definitionNodes = append(definitionNodes, body.nodes...)
		}
	}
	var primary estimatedPlan
	if wp.primary != nil {
		primary = db.estimateQueryPlan(*wp.primary, ctx)
	} else {
		stmt := statement{Insert: wp.body.Insert, Update: wp.body.Update, Delete: wp.body.Delete, Merge: wp.body.Merge}
		nodes, err := db.estimateExplainScoped(&stmt, wp.bindings, ctx)
		if err != nil {
			return nil, err
		}
		primary = estimatedPlan{root: nodes[0], nodes: nodes}
	}
	root := addPlanEstimates(contribution, primary.root)
	root.rows, root.logicalRows = primary.root.rows, primary.root.logicalRows
	nodes := []planEstimate{root}
	nodes = append(nodes, definitionNodes...)
	nodes = append(nodes, primary.nodes...)
	return nodes, nil
}
