package jed

// implication.go — the partial-index predicate-implication prover (spec/design/indexes.md §9.1):
// does a query's WHERE (a list of filter expressions, each an AND-chain) imply a partial index's
// predicate? A deterministic, bounded subset of PostgreSQL's predtest.c. Sound-if-incomplete: false
// means "not proven", which only costs the index (a correct full scan + residual filter).
//
// The filter is in GLOBAL column coordinates; the predicate is table-local and is matched shifted by
// offset (the relation's global column base), exactly as rexprEqShifted does.

import "strings"

// implicationStepBudget is the prover's step budget (indexes.md §9.1): every invocation of one of its
// three procedures consumes one step, and an exhausted budget answers "not proven".
const implicationStepBudget = 10_000

// implicationMaxArray is the largest `x = ANY(array)` premise the prover expands (PostgreSQL's
// MAX_SAOP_ARRAY_SIZE).
const implicationMaxArray = 100

// filtersImplyPredicate reports whether the conjunction of filters implies the partial-index
// predicate pred (indexes.md §9.1).
func filtersImplyPredicate(filters []*rExpr, pred *rExpr, offset int) bool {
	var conjuncts []*rExpr
	for _, f := range filters {
		conjuncts = implicationFlattenAnd(f, conjuncts)
	}
	p := &implicationProver{offset: offset, steps: implicationStepBudget}
	return p.impliedByConjuncts(conjuncts, pred)
}

// filterImpliesPredicate is the single-filter form of filtersImplyPredicate.
func filterImpliesPredicate(filter, pred *rExpr, offset int) bool {
	return filtersImplyPredicate([]*rExpr{filter}, pred, offset)
}

// predicateRejectsNull reports whether pred (table-local) is NULL-rejecting (indexes.md §9.3): never
// TRUE for a row whose every column is NULL, as for a NULL-extended outer-join row. A syntactic,
// conservative test.
func predicateRejectsNull(pred *rExpr) bool {
	bare := func(e *rExpr) bool { return e != nil && e.kind == reColumn }
	switch pred.kind {
	case reAnd:
		return predicateRejectsNull(pred.lhs) || predicateRejectsNull(pred.rhs)
	case reOr:
		return predicateRejectsNull(pred.lhs) && predicateRejectsNull(pred.rhs)
	case reInList:
		for _, operand := range pred.sargs {
			if !predicateRejectsNull(operand) {
				return false
			}
		}
		return true
	case reCompare:
		return bare(pred.lhs) || bare(pred.rhs)
	case reIsNull:
		return pred.negated && bare(pred.operand)
	case reColumn:
		return true
	case reNot:
		return bare(pred.operand)
	case reQuantified:
		return !pred.quantAll && bare(pred.lhs)
	case reLike, reRegex:
		return bare(pred.lhs)
	default:
		return false
	}
}

func implicationFlattenAnd(e *rExpr, out []*rExpr) []*rExpr {
	if e.kind == reAnd {
		out = implicationFlattenAnd(e.lhs, out)
		return implicationFlattenAnd(e.rhs, out)
	}
	return append(out, e)
}

// proverConstKind is one comparable scalar family of a prover constant.
type proverConstKind uint8

const (
	pcInt proverConstKind = iota
	pcText
	pcDecimal
	pcDate
	pcTime
	pcTimestamp
	pcTimestamptz
	pcBool
	// pcHostInt / pcHostBytes: a host type's constant (proverConst.host names the type), ordered
	// by its class: an integer class numerically, a bytes class by its body (layout-classes.md
	// §13.1).
	pcHostInt
	pcHostBytes
)

// proverConst is a comparison constant the prover can order: one scalar family, compared within its
// own family (and integer against decimal, by value).
type proverConst struct {
	kind proverConstKind
	i    int64  // pcInt / pcDate / pcTime / pcTimestamp / pcTimestamptz / pcBool (0/1)
	s    string // pcText / pcHostBytes
	dec  Decimal
	host string // pcHostInt / pcHostBytes: the host type's name
}

// proverHostConst is a host value's prover constant.
func proverHostConst(v Value) (proverConst, bool) {
	if v.isBytea() {
		// A bytea constant is no prover constant, as before bytea was a preloaded type (a pin all
		// cores share; layout-classes.md §13.7).
		return proverConst{}, false
	}
	if v.hostInline() {
		return proverConst{kind: pcHostInt, i: v.num, host: v.hostType().name}, true
	}
	// A custom-key value's bytes are not its order (host-types.md §2.3): no prover constant.
	if !v.hostType().comparable() || v.hostType().customKey() {
		return proverConst{}, false
	}
	return proverConst{kind: pcHostBytes, s: v.str(), host: v.hostType().name}, true
}

func proverConstFromRExpr(e *rExpr) (proverConst, bool) {
	switch e.kind {
	case reConstInt:
		return proverConst{kind: pcInt, i: e.cInt}, true
	case reConstText:
		return proverConst{kind: pcText, s: e.cText}, true
	case reConstDecimal:
		return proverConst{kind: pcDecimal, dec: e.cDec}, true
	case reConstDate:
		return proverConst{kind: pcDate, i: int64(int32(e.cInt))}, true
	case reConstTime:
		return proverConst{kind: pcTime, i: e.cInt}, true
	case reConstTimestamp:
		return proverConst{kind: pcTimestamp, i: e.cInt}, true
	case reConstTimestamptz:
		return proverConst{kind: pcTimestamptz, i: e.cInt}, true
	case reConstBool:
		return proverBool(e.cBool), true
	case reConstHost:
		return proverHostConst(e.cHost)
	}
	return proverConst{}, false
}

func proverConstFromValue(v Value) (proverConst, bool) {
	switch v.kind {
	case ValInt:
		return proverConst{kind: pcInt, i: v.num}, true
	case ValText:
		return proverConst{kind: pcText, s: v.str()}, true
	case ValDecimal:
		return proverConst{kind: pcDecimal, dec: *v.decimal()}, true
	case ValDate:
		return proverConst{kind: pcDate, i: v.num}, true
	case ValTime:
		return proverConst{kind: pcTime, i: v.num}, true
	case ValTimestamp:
		return proverConst{kind: pcTimestamp, i: v.num}, true
	case ValTimestamptz:
		return proverConst{kind: pcTimestamptz, i: v.num}, true
	case ValBool:
		return proverBool(v.num != 0), true
	case ValHost:
		return proverHostConst(v)
	}
	return proverConst{}, false
}

func proverBool(b bool) proverConst {
	if b {
		return proverConst{kind: pcBool, i: 1}
	}
	return proverConst{kind: pcBool, i: 0}
}

// cmp is the order of two constants of the same family, or of an integer and a decimal (by value);
// ok=false across any other pair of families (never compared).
func (a proverConst) cmp(b proverConst) (int, bool) {
	switch {
	case a.kind == pcInt && b.kind == pcDecimal:
		return decimalFromInt64(a.i).Cmp(b.dec), true
	case a.kind == pcDecimal && b.kind == pcInt:
		return a.dec.Cmp(decimalFromInt64(b.i)), true
	}
	if a.kind != b.kind || a.host != b.host {
		return 0, false
	}
	switch a.kind {
	case pcText, pcHostBytes:
		return strings.Compare(a.s, b.s), true
	case pcDecimal:
		return a.dec.Cmp(b.dec), true
	default:
		switch {
		case a.i < b.i:
			return -1, true
		case a.i > b.i:
			return 1, true
		}
		return 0, true
	}
}

// constSrcKind is where a premise atom's constant comes from.
type constSrcKind uint8

const (
	// srcLit is a literal (constSrc.lit).
	srcLit constSrcKind = iota
	// srcParam is a bound parameter $N (constSrc.param), read only when the comparison needs its
	// value (estimator.md §6.1).
	srcParam
	// srcBool is the true / false of a bare boolean atom (constSrc.b).
	srcBool
)

// constSrc is where a premise atom's constant comes from: a literal, a bound parameter, or the
// boolean of a bare boolean atom.
type constSrc struct {
	kind  constSrcKind
	lit   *rExpr // srcLit
	param *rExpr // srcParam: the reParam node (its index and planning frame)
	b     bool   // srcBool
}

// constSrcOf is e as a constant source: a parameter, or a literal the prover can order.
func constSrcOf(e *rExpr) (constSrc, bool) {
	if e.kind == reParam {
		return constSrc{kind: srcParam, param: e}, true
	}
	if _, ok := proverConstFromRExpr(e); ok {
		return constSrc{kind: srcLit, lit: e}, true
	}
	return constSrc{}, false
}

// read is the constant; a parameter reads its bound value (ok=false in a probe frame, which marks
// the statement parameter-sensitive, and for a NULL or non-prover value).
func (s constSrc) read() (proverConst, bool) {
	switch s.kind {
	case srcLit:
		return proverConstFromRExpr(s.lit)
	case srcBool:
		return proverBool(s.b), true
	default:
		v, ok := s.param.plan.boundValue(s.param.index)
		if !ok {
			return proverConst{}, false
		}
		return proverConstFromValue(v)
	}
}

// implicationAtom is a comparison atom `operand op const` (indexes.md §9.1): a comparison with a
// prover constant or a parameter on one side (normalized to the right, the operator flipped when it
// is on the left; the right side tried first), NOT of one (the operator negated), a bare column
// (`col = true`), or NOT of a bare column (`col = false`). cOrder is whether the comparison carried
// no collation — only then may an ordering operator take part in a proof.
type implicationAtom struct {
	operand *rExpr
	op      binaryOp
	value   constSrc
	cOrder  bool
}

func comparisonAtom(w *rExpr) (implicationAtom, bool) {
	switch w.kind {
	case reCompare:
		cOrder := w.collation == nil
		if value, ok := constSrcOf(w.rhs); ok {
			return implicationAtom{operand: w.lhs, op: w.op, value: value, cOrder: cOrder}, true
		}
		if value, ok := constSrcOf(w.lhs); ok {
			return implicationAtom{operand: w.rhs, op: flipCompare(w.op), value: value, cOrder: cOrder}, true
		}
		return implicationAtom{}, false
	case reColumn:
		return implicationAtom{operand: w, op: opEq, value: constSrc{kind: srcBool, b: true}, cOrder: true}, true
	case reNot:
		inner := w.operand
		switch inner.kind {
		case reColumn:
			return implicationAtom{operand: inner, op: opEq, value: constSrc{kind: srcBool, b: false}, cOrder: true}, true
		case reCompare:
			a, ok := comparisonAtom(inner)
			if !ok {
				return implicationAtom{}, false
			}
			a.op = negateCompare(a.op)
			return a, true
		}
	}
	return implicationAtom{}, false
}

// negateCompare is the operator whose result is the negation of op's for non-NULL operands.
func negateCompare(op binaryOp) binaryOp {
	switch op {
	case opEq:
		return opNe
	case opNe:
		return opEq
	case opLt:
		return opGe
	case opLe:
		return opGt
	case opGt:
		return opLe
	case opGe:
		return opLt
	}
	return op
}

// comparisonImplies reports whether `x op1 c1` (TRUE) implies `x op2 c2`, given ord = cmp(c1, c2).
// PostgreSQL's btree implication table (predtest.c BT_implic_table), over a total order.
func comparisonImplies(op1, op2 binaryOp, ord int) bool {
	switch op1 {
	case opEq:
		switch op2 {
		case opEq:
			return ord == 0
		case opNe:
			return ord != 0
		case opLt:
			return ord < 0
		case opLe:
			return ord <= 0
		case opGt:
			return ord > 0
		case opGe:
			return ord >= 0
		}
		return false
	case opLt:
		return (op2 == opLt || op2 == opLe || op2 == opNe) && ord <= 0
	case opLe:
		switch op2 {
		case opLt, opNe:
			return ord < 0
		case opLe:
			return ord <= 0
		}
		return false
	case opGt:
		return (op2 == opGt || op2 == opGe || op2 == opNe) && ord >= 0
	case opGe:
		switch op2 {
		case opGt, opNe:
			return ord > 0
		case opGe:
			return ord >= 0
		}
		return false
	case opNe:
		return op2 == opNe && ord == 0
	}
	return false
}

// comparisonRefutes reports whether `x op1 c1` (TRUE) makes `x op2 c2` FALSE, given
// ord = cmp(c1, c2). PostgreSQL's btree refutation table (predtest.c BT_refute_table): x is
// non-NULL, so the predicate is FALSE exactly when it is not TRUE.
func comparisonRefutes(op1, op2 binaryOp, ord int) bool {
	switch op1 {
	case opEq:
		return !comparisonImplies(opEq, op2, ord)
	case opLt:
		return (op2 == opEq || op2 == opGe || op2 == opGt) && ord <= 0
	case opLe:
		switch op2 {
		case opEq, opGe:
			return ord < 0
		case opGt:
			return ord <= 0
		}
		return false
	case opGt:
		return (op2 == opLt || op2 == opLe || op2 == opEq) && ord >= 0
	case opGe:
		switch op2 {
		case opLt:
			return ord >= 0
		case opLe, opEq:
			return ord > 0
		}
		return false
	case opNe:
		return op2 == opEq && ord == 0
	}
	return false
}

type implicationProver struct {
	offset int
	steps  int
}

// implicationMentions reports whether the prover's descent through p (AND / OR / NOT / IN-list /
// comparison / NULL test) reaches a sub-expression structurally equal to x — the gate before a
// parameter premise is read: without such an atom no proof could use the value.
func implicationMentions(p, x *rExpr, offset int) bool {
	if rexprEqShifted(x, p, offset) {
		return true
	}
	switch p.kind {
	case reAnd, reOr:
		return implicationMentions(p.lhs, x, offset) || implicationMentions(p.rhs, x, offset)
	case reInList:
		for _, o := range p.sargs {
			if implicationMentions(o, x, offset) {
				return true
			}
		}
		return false
	case reNot:
		return implicationMentions(p.operand, x, offset)
	case reCompare:
		return rexprEqShifted(x, p.lhs, offset) || rexprEqShifted(x, p.rhs, offset)
	case reIsNull:
		return rexprEqShifted(x, p.operand, offset)
	}
	return false
}

// premiseValue is a premise's constant, read for a proof against p: a parameter is read only when
// p mentions the premise's operand.
func premiseValue(a implicationAtom, p *rExpr, offset int) (proverConst, bool) {
	if a.value.kind == srcParam && !implicationMentions(p, a.operand, offset) {
		return proverConst{}, false
	}
	return a.value.read()
}

func (p *implicationProver) tick() bool {
	if p.steps == 0 {
		return false
	}
	p.steps--
	return true
}

// impliedByConjuncts is procedure 1 — the filter's top-level conjunct list ws implies pred.
func (p *implicationProver) impliedByConjuncts(ws []*rExpr, pred *rExpr) bool {
	if !p.tick() {
		return false
	}
	if pred.kind == reAnd {
		return p.impliedByConjuncts(ws, pred.lhs) && p.impliedByConjuncts(ws, pred.rhs)
	}
	for _, w := range ws {
		if p.clauseImplies(w, pred) {
			return true
		}
	}
	switch pred.kind {
	case reOr:
		return p.impliedByConjuncts(ws, pred.lhs) || p.impliedByConjuncts(ws, pred.rhs)
	case reInList:
		// An IN list is an n-ary OR of its equalities (indexes.md §9.1).
		for _, operand := range pred.sargs {
			if p.impliedByConjuncts(ws, operand) {
				return true
			}
		}
		return false
	case reNot:
		return p.refutedByConjuncts(ws, pred.operand)
	}
	return false
}

// refutedByConjuncts is procedure 1′ — the filter's top-level conjunct list ws makes q FALSE, so
// implies NOT q (PostgreSQL pushes NOT down before proving; this is that push, taken lazily).
func (p *implicationProver) refutedByConjuncts(ws []*rExpr, q *rExpr) bool {
	if !p.tick() {
		return false
	}
	switch q.kind {
	case reOr:
		return p.refutedByConjuncts(ws, q.lhs) && p.refutedByConjuncts(ws, q.rhs)
	case reInList:
		for _, operand := range q.sargs {
			if !p.refutedByConjuncts(ws, operand) {
				return false
			}
		}
		return true
	}
	for _, w := range ws {
		if p.clauseRefutes(w, q) {
			return true
		}
	}
	switch q.kind {
	case reAnd:
		return p.refutedByConjuncts(ws, q.lhs) || p.refutedByConjuncts(ws, q.rhs)
	case reNot:
		return p.impliedByConjuncts(ws, q.operand)
	}
	return false
}

// clauseImplies is procedure 2 — one filter clause w implies pred.
func (p *implicationProver) clauseImplies(w, pred *rExpr) bool {
	if !p.tick() {
		return false
	}
	if rexprEqShifted(w, pred, p.offset) {
		return true
	}
	if pred.kind == reAnd {
		return p.clauseImplies(w, pred.lhs) && p.clauseImplies(w, pred.rhs)
	}
	switch w.kind {
	case reOr:
		return p.clauseImplies(w.lhs, pred) && p.clauseImplies(w.rhs, pred)
	case reInList:
		for _, operand := range w.sargs {
			if !p.clauseImplies(operand, pred) {
				return false
			}
		}
		return true
	case reAnd:
		return p.clauseImplies(w.lhs, pred) || p.clauseImplies(w.rhs, pred)
	}
	if operand, elems, cOrder, ok := p.anyArrayPremise(w, pred); ok {
		// `x = ANY(array)` is TRUE only when x equals some non-NULL element, so it implies pred iff
		// every non-NULL element's `x = e` does (and at least one element is non-NULL).
		any := false
		for _, e := range elems {
			if e == nil {
				continue
			}
			any = true
			if !p.atomImplies(operand, opEq, *e, cOrder, pred) {
				return false
			}
		}
		return any
	}
	if pred.kind == reOr {
		if p.clauseImplies(w, pred.lhs) || p.clauseImplies(w, pred.rhs) {
			return true
		}
	}
	if pred.kind == reInList {
		for _, operand := range pred.sargs {
			if p.clauseImplies(w, operand) {
				return true
			}
		}
	}
	if pred.kind == reNot && p.clauseRefutes(w, pred.operand) {
		return true
	}
	a, ok := comparisonAtom(w)
	if !ok {
		return false
	}
	value, ok := premiseValue(a, pred, p.offset)
	if !ok {
		return false
	}
	return p.atomImplies(a.operand, a.op, value, a.cOrder, pred)
}

// atomImplies is procedure 3 — a premise atom `x op1 c1` implies pred.
func (p *implicationProver) atomImplies(x *rExpr, op1 binaryOp, c1 proverConst, cOrder1 bool, pred *rExpr) bool {
	if !p.tick() {
		return false
	}
	switch pred.kind {
	case reAnd:
		return p.atomImplies(x, op1, c1, cOrder1, pred.lhs) && p.atomImplies(x, op1, c1, cOrder1, pred.rhs)
	case reOr:
		return p.atomImplies(x, op1, c1, cOrder1, pred.lhs) || p.atomImplies(x, op1, c1, cOrder1, pred.rhs)
	case reInList:
		for _, operand := range pred.sargs {
			if p.atomImplies(x, op1, c1, cOrder1, operand) {
				return true
			}
		}
		return false
	case reIsNull:
		// A TRUE comparison with a non-NULL scalar constant has a non-NULL operand.
		if pred.negated {
			return rexprEqShifted(x, pred.operand, p.offset)
		}
	case reNot:
		return p.atomRefutes(x, op1, c1, cOrder1, pred.operand)
	}
	return p.atomCompare(x, op1, c1, cOrder1, pred, comparisonImplies)
}

// atomCompare is the comparison step shared by procedures 3 and 5: pred is a comparison atom
// `y op2 c2` on the premise's operand, with an ordering operator only between uncollated
// comparisons, and table(op1, op2, cmp(c1, c2)).
func (p *implicationProver) atomCompare(x *rExpr, op1 binaryOp, c1 proverConst, cOrder1 bool, pred *rExpr, table func(op1, op2 binaryOp, ord int) bool) bool {
	b, ok := comparisonAtom(pred)
	if !ok {
		return false
	}
	if !rexprEqShifted(x, b.operand, p.offset) {
		return false
	}
	ordering := func(op binaryOp) bool { return op != opEq && op != opNe }
	if (ordering(op1) || ordering(b.op)) && !(cOrder1 && b.cOrder) {
		return false
	}
	// The predicate is stored DDL: its constants are literals, never parameters.
	c2, ok := b.value.read()
	if !ok {
		return false
	}
	ord, ok := c1.cmp(c2)
	if !ok {
		return false
	}
	return table(op1, b.op, ord)
}

// clauseRefutes is procedure 4 — one filter clause w makes q FALSE (strong refutation, so w implies
// NOT q).
func (p *implicationProver) clauseRefutes(w, q *rExpr) bool {
	if !p.tick() {
		return false
	}
	switch q.kind {
	case reOr:
		return p.clauseRefutes(w, q.lhs) && p.clauseRefutes(w, q.rhs)
	case reInList:
		for _, operand := range q.sargs {
			if !p.clauseRefutes(w, operand) {
				return false
			}
		}
		return true
	case reAnd:
		return p.clauseRefutes(w, q.lhs) || p.clauseRefutes(w, q.rhs)
	}
	switch w.kind {
	case reAnd:
		return p.clauseRefutes(w.lhs, q) || p.clauseRefutes(w.rhs, q)
	case reOr:
		return p.clauseRefutes(w.lhs, q) && p.clauseRefutes(w.rhs, q)
	case reInList:
		for _, operand := range w.sargs {
			if !p.clauseRefutes(operand, q) {
				return false
			}
		}
		return true
	}
	// `NOT r` TRUE makes r FALSE.
	if w.kind == reNot && rexprEqShifted(w.operand, q, p.offset) {
		return true
	}
	// `x IS NULL` and `x IS NOT NULL` make each other FALSE.
	if w.kind == reIsNull && q.kind == reIsNull && w.negated != q.negated &&
		rexprEqShifted(w.operand, q.operand, p.offset) {
		return true
	}
	if operand, elems, cOrder, ok := p.anyArrayPremise(w, q); ok {
		any := false
		for _, e := range elems {
			if e == nil {
				continue
			}
			any = true
			if !p.atomRefutes(operand, opEq, *e, cOrder, q) {
				return false
			}
		}
		return any
	}
	if q.kind == reNot && p.clauseImplies(w, q.operand) {
		return true
	}
	a, ok := comparisonAtom(w)
	if !ok {
		return false
	}
	value, ok := premiseValue(a, q, p.offset)
	if !ok {
		return false
	}
	return p.atomRefutes(a.operand, a.op, value, a.cOrder, q)
}

// atomRefutes is procedure 5 — a premise atom `x op1 c1` makes q FALSE.
func (p *implicationProver) atomRefutes(x *rExpr, op1 binaryOp, c1 proverConst, cOrder1 bool, q *rExpr) bool {
	if !p.tick() {
		return false
	}
	switch q.kind {
	case reOr:
		return p.atomRefutes(x, op1, c1, cOrder1, q.lhs) && p.atomRefutes(x, op1, c1, cOrder1, q.rhs)
	case reInList:
		for _, operand := range q.sargs {
			if !p.atomRefutes(x, op1, c1, cOrder1, operand) {
				return false
			}
		}
		return true
	case reAnd:
		return p.atomRefutes(x, op1, c1, cOrder1, q.lhs) || p.atomRefutes(x, op1, c1, cOrder1, q.rhs)
	case reIsNull:
		// The premise's operand is non-NULL.
		if !q.negated {
			return rexprEqShifted(x, q.operand, p.offset)
		}
	case reNot:
		return p.atomImplies(x, op1, c1, cOrder1, q.operand)
	}
	return p.atomCompare(x, op1, c1, cOrder1, q, comparisonRefutes)
}

// anyArrayPremise recognizes `x = ANY(array)` over a constant array — or a bound array parameter,
// read only when pred mentions x — of at most implicationMaxArray elements, as its operand and the
// elements (nil for a NULL element, which never makes the ANY TRUE; any other non-prover element
// makes the whole premise unusable), plus whether the quantifier carried no collation.
func (p *implicationProver) anyArrayPremise(w, pred *rExpr) (operand *rExpr, elems []*proverConst, cOrder bool, ok bool) {
	if w.kind != reQuantified || w.op != opEq || w.quantAll || w.rowWise {
		return nil, nil, false, false
	}
	arr := w.rhs
	switch {
	case arr.kind == reConstArray:
		if elems, ok = implicationArrayElems(arr.cArray.Elements); !ok {
			return nil, nil, false, false
		}
	case arr.kind == reParam:
		if !implicationMentions(pred, w.lhs, p.offset) {
			return nil, nil, false, false
		}
		v, bound := arr.plan.boundValue(arr.index)
		if !bound || v.kind != ValArray {
			return nil, nil, false, false
		}
		if elems, ok = implicationArrayElems(v.arrayVal().Elements); !ok {
			return nil, nil, false, false
		}
	case arr.kind == reArray && !arr.nested:
		if len(arr.sargs) > implicationMaxArray {
			return nil, nil, false, false
		}
		for _, e := range arr.sargs {
			switch e.kind {
			case reConstNull:
				elems = append(elems, nil)
			case reParam:
				if !implicationMentions(pred, w.lhs, p.offset) {
					return nil, nil, false, false
				}
				v, bound := e.plan.boundValue(e.index)
				if !bound {
					return nil, nil, false, false
				}
				if v.kind == ValNull {
					elems = append(elems, nil)
					continue
				}
				c, cok := proverConstFromValue(v)
				if !cok {
					return nil, nil, false, false
				}
				elems = append(elems, &c)
			default:
				c, cok := proverConstFromRExpr(e)
				if !cok {
					return nil, nil, false, false
				}
				elems = append(elems, &c)
			}
		}
	default:
		return nil, nil, false, false
	}
	return w.lhs, elems, w.collation == nil, true
}

// implicationArrayElems is the elements of a constant array premise, at most implicationMaxArray
// (nil for a NULL element); ok=false for a longer array or a non-prover element.
func implicationArrayElems(elements []Value) ([]*proverConst, bool) {
	if len(elements) > implicationMaxArray {
		return nil, false
	}
	out := make([]*proverConst, 0, len(elements))
	for _, v := range elements {
		if v.kind == ValNull {
			out = append(out, nil)
			continue
		}
		c, ok := proverConstFromValue(v)
		if !ok {
			return nil, false
		}
		out = append(out, &c)
	}
	return out, true
}
