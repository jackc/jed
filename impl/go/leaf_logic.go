package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
	"sort"
)

// A single integer comparison can also be fused into an aggregate
// run. Other consumers use selectRows for every supported filter.
type leafFilter struct {
	wide       *wideWindow
	predicate  int // integer comparison column, -1 otherwise
	selection  rangeFold32
	logic      *leafPredicate
	native     *typedExpressions
	filterCost int64 // last batch, excluded from the refund on a later WHERE error
}

func compileLeafFilter(plan *selectPlan, types []colType, env *evalEnv) (leafFilter, bool) {
	p := leafFilter{predicate: -1, selection: rangeFold32{span: math.MaxUint32}}
	if plan.filter == nil {
		return p, true
	}
	var program typedExpressions
	test := program.predicate(plan.filter, types, plan.relMasks[0], env, true, &p.selection.charge)
	if test == nil {
		return leafFilter{}, false
	}
	if len(program.batch.columns) != 0 {
		p.native = &program
		p.selection.charge += program.branchBound
		p.logic, p.selection.filtered = test, true
	} else if test.kind == reCompare && test.bytes == nil && !test.floating && types[test.column].keyAt == 0 && !types[test.column].Scalar.isClass(layoutInt64) {
		p.predicate, p.selection = test.column, test.test.narrow()
	} else {
		p.logic, p.selection.filtered = test, true
	}
	return p, true
}

func (p *leafFilter) bindFilter(l *paxLeaf) bool {
	if p.native != nil && !p.native.accepts(l) {
		return false
	}
	if p.logic != nil {
		return p.logic.bind(l)
	}
	return p.predicate < 0 || l.regions[p.predicate].canFold32()
}

// A bound byte test proves that its entire column has no scan units,
// including positions skipped by short circuiting.
func (p *leafFilter) coversBytes(c int) bool {
	if p.native != nil {
		// acceptsTyped validates all spans, even on a skipped branch.
		if x := p.native.boundInput(c); x != nil && p.native.batch.columns[x.slot].class == layoutVarbytes {
			return true
		}
	}
	return p.logic != nil && p.logic.coversBytes(c)
}

// Keep the planned tree, including the distinction between the top-level
// WHERE conjunction and an AND whose three-valued result is observable.
type leafPredicate struct {
	kind             rExprKind
	left, right      *leafPredicate
	filterAnd        bool
	column           int
	negated          bool
	floating         bool
	test             wordTest
	keyFirst, keyEnd int // interval on an elided leading key, rebound per leaf
	bytes            *leafBytes
	computed         *typedComparison
	boolean          *typedExpr
	charge           int64
}

// The sum of all node charges bounds a row before execution, including
// every possible right operand. Only reached branches incur actual costs.
func (program *typedExpressions) predicate(e *rExpr, types []colType, mask []bool, env *evalEnv, filter bool, bound *int64) *leafPredicate {
	p := &leafPredicate{kind: e.kind}
	switch e.kind {
	case reColumn, reConstBool, reParam, reCase, reCoalesce, reNullIf:
		p.boolean = program.bind(e, types, env)
		if p.boolean == nil || program.batch.columns[p.boolean.slot].class != layoutBool {
			return nil
		}
		p.charge = p.boolean.cost
	case reInList:
		// The resolver already supplied the comparisons in evaluation
		// order. A short list is exactly a left-deep OR, including the
		// up-front connective cost and UNKNOWN on a NULL miss. Keep
		// longer lists on the iterative evaluator to bound tree depth.
		if len(e.sargs) == 0 || len(e.sargs) > maxTypedSlots {
			return nil
		}
		left := program.predicate(e.sargs[0], types, mask, env, false, bound)
		if left == nil {
			return nil
		}
		for _, operand := range e.sargs[1:] {
			right := program.predicate(operand, types, mask, env, false, bound)
			if right == nil {
				return nil
			}
			left = &leafPredicate{kind: reOr, left: left, right: right, charge: operatorCost("or")}
			*bound += left.charge
		}
		return left
	case reAnd, reOr:
		if e.kind == reAnd {
			p.filterAnd = filter
			p.charge = operatorCost("and")
		} else {
			p.charge = operatorCost("or")
		}
		p.left = program.predicate(e.lhs, types, mask, env, p.filterAnd, bound)
		if p.left == nil {
			return nil
		}
		p.right = program.predicate(e.rhs, types, mask, env, p.filterAnd, bound)
		if p.right == nil {
			return nil
		}
		// A WHERE conjunction reaches the second comparison only on
		// TRUE. Both leaves have already contributed their upper bounds.
		if p.filterAnd && p.left.bytes.canPair(p.right.bytes) {
			p.left.bytes.second = p.right.bytes.atom
			p.left.charge += p.charge
			*bound += p.charge
			return p.left
		}
	case reNot:
		p.charge = operatorCost("not")
		p.left = program.predicate(e.operand, types, mask, env, false, bound)
		if p.left == nil {
			return nil
		}
	case reIsNull, reCompare, reLike:
		if e.kind == reCompare && (decimalInput(e.lhs, types) || decimalInput(e.rhs, types)) {
			if e.collation != nil {
				return nil
			}
			left, right := program.decimalOperand(e.lhs, types, env), program.decimalOperand(e.rhs, types, env)
			if left == nil || right == nil {
				return nil
			}
			p.computed = &typedComparison{left: left, right: right, op: e.op}
			p.charge = operatorCost(e.op.catalogName()) + left.cost + right.cost
			// Bound alignment before a batch can cross a cost checkpoint.
			a, b := program.batch.columns[left.slot].decScale, program.batch.columns[right.slot].decScale
			*bound += costs.DecimalWork * (decGroups(39+uint32(int(max(a, b, 0))-int(min(a, b, 0)))) - 1)
			break
		}
		if e.kind == reCompare && (computedText(e.lhs) || computedText(e.rhs)) {
			if e.collation != nil {
				return nil
			}
			l, r := program.bindText(e.lhs, types, env), program.bindText(e.rhs, types, env)
			if l == nil || r == nil {
				return nil
			}
			p.computed = &typedComparison{left: l, right: r, op: e.op}
			p.charge = operatorCost(e.op.catalogName()) + l.cost + r.cost
			// At least one side fits in the computed text window.
			*bound += costs.VarlenCompare * textScratchLimit
			break
		}
		if e.kind == reLike && computedText(e.lhs) {
			if e.collation != nil || e.insensitive {
				return nil
			}
			a := compileLikeAtom(e, -1, env)
			x := program.bindText(e.lhs, types, env)
			if a == nil || x == nil {
				return nil
			}
			p.column = -1
			p.bytes = &leafBytes{atom: a, input: x}
			p.charge = a.base + x.cost
			break
		}
		if program.nativeInputs {
			if e.collation != nil {
				return nil
			}
			if p.bindComputed(program, e, types, env) {
				// Branch tests have no scan mask and need a fixed per-row
				// bound. A text NULL test still has a fixed charge.
				if mask == nil && e.kind == reCompare && program.batch.columns[p.computed.left.slot].class == layoutVarbytes {
					return nil
				}
				break
			}
		} else if e.kind == reCompare {
			if e.collation != nil {
				return nil
			}
			if c, f, ok := compileWordComparison(e, types, env); ok {
				p.column, p.test, p.charge = c, f, f.charge
				p.floating = leafFloatType(&types[c])
				break
			}
		}
		a := compileSpanAtom(e, types, mask, env)
		if a == nil {
			if program.nativeInputs || !p.bindComputed(program, e, types, env) {
				return nil
			}
			break
		}
		p.column, p.negated, p.charge = a.col, a.negated, costs.OperatorEval
		t := &types[a.col]
		if a.kind == atomNullTest && leafBool(t) {
			if !p.bindComputed(program, e, types, env) {
				return nil
			}
			break
		}
		if !program.nativeInputs && a.kind == atomNullTest && (leafIntegerType(t) || leafFloatType(t)) {
			p.floating = leafFloatType(t)
			break
		}
		if !stringPayload(*t) || !t.Scalar.isClass(layoutVarbytes) {
			return nil
		}
		p.bytes = &leafBytes{atom: a}
		if program.nativeInputs {
			if !leafTextKey(t) {
				return nil
			}
			p.bytes.input = program.input(a.col, layoutVarbytes)
			if p.bytes.input == nil {
				return nil
			}
		}
		if a.kind != atomNullTest {
			p.charge = a.base
			*bound += costs.VarlenCompare * int64(max(0, a.kWidth-1))
		}
	default:
		return nil
	}
	*bound += p.charge
	return p
}

func (p *leafPredicate) coversBytes(c int) bool {
	if p.left == nil {
		return p.bytes != nil && p.column == c
	}
	return p.left.coversBytes(c) || p.right != nil && p.right.coversBytes(c)
}

func (p *leafPredicate) bind(l *paxLeaf) bool {
	if p.computed != nil || p.boolean != nil {
		return true // inputs validated together by typedExpressions.accepts
	}
	if p.left != nil {
		return p.left.bind(l) && (p.right == nil || p.right.bind(l))
	}
	if p.bytes != nil {
		return p.bytes.input != nil || p.bytes.bind(&l.regions[p.column], l.dw)
	}
	r := &l.regions[p.column]
	if p.floating {
		return r.body != nil && !r.isFOR && !r.elided
	}
	if !r.elided {
		return r.canFoldInteger()
	}
	if r.keyAt != 0 || (r.width != 2 && r.width != 4 && r.width != 8) || p.kind != reCompare {
		return false
	}
	// The leading member's sign-flipped words are sorted, even with
	// repeated values in a composite key. A wrapped interval excludes
	// one contiguous run. Search its complement and invert the result.
	lo, hi := p.test.start, p.test.start+p.test.span
	if r.width <= 4 {
		hi &= math.MaxUint32
	}
	p.negated = hi < lo
	if p.negated {
		lo, hi = hi+1, lo-1
	}
	bias := uint64(r.bias32())
	p.keyFirst = sort.Search(l.n, func(i int) bool { return l.fixedU64(r, i)+bias >= lo })
	p.keyEnd = sort.Search(l.n, func(i int) bool { return l.fixedU64(r, i)+bias > hi })
	return true
}

// Positions in neither set are UNKNOWN or inactive. Only reached rows
// pay for the node, even if the SIMD comparison covers a full vector.
type leafTruth struct {
	yes, no [4]uint64
}

// Store three-valued results in the same slots as packed columns.
// An inactive position has neither bit set and is safe to ignore.
func (c *batchColumn) storeTruth(t leafTruth) {
	*c.truth = t.yes
	for j := range t.yes {
		binary.BigEndian.PutUint64(c.nulls[8*j:], ^(t.yes[j] | t.no[j]))
	}
}

// A compound filter and its aggregate may share one restored i64
// column. Populate only on the first comparison reached in this batch.
type wideWindow struct {
	column int
	loaded bool
	values [typedBatchRows]uint64
}

func (p *leafPredicate) comparesInteger(c int) bool {
	if p.left != nil {
		return p.left.comparesInteger(c) || p.right != nil && p.right.comparesInteger(c)
	}
	return p.kind == reCompare && p.column == c && !p.floating && p.bytes == nil && p.computed == nil
}

type predicateBatch struct {
	wide        *wideWindow
	regions     []paxRegion
	first, rows int
	charge      int64
	native      *typedBatch
	failed      bool
	perRow      *[typedBatchRows]int64 // exact prefix cost for lazy pulls
}

func selectedCount(words *[4]uint64) int {
	return bits.OnesCount64(words[0]) + bits.OnesCount64(words[1]) +
		bits.OnesCount64(words[2]) + bits.OnesCount64(words[3])
}

// Word consumers need an explicit set of positions even without a WHERE.
func (p *leafFilter) selectWords(l *paxLeaf, first, rows int, words *[4]uint64) (int, int64, bool) {
	var selected [32]byte
	kept, charge, ok := p.selectRows(l, first, rows, &selected)
	if kept != 0 {
		selectionWords(words, &selected, rows, p.selection.filtered)
	}
	return kept, charge, ok
}

func selectionWords(words *[4]uint64, selected *[32]byte, rows int, filtered bool) {
	for j := 0; j < rows; j += 64 {
		if filtered {
			words[j/64] = binary.BigEndian.Uint64(selected[j/8:])
		} else {
			words[j/64] = uint64(math.MaxUint64) << (64 - min(64, rows-j))
		}
	}
}

// Return the cost separately so grouping can still decline the batch.
// The caller supplies a zeroed bitmap.
func (p *leafFilter) selectRows(l *paxLeaf, first, rows int, match *[32]byte) (int, int64, bool) {
	if p.logic == nil {
		if !p.selection.filtered {
			return rows, 0, true
		}
		c := crossLeaf32{filter: &l.regions[p.predicate]}
		kept, _ := c.selectRows(first, rows, p.selection, nil, match)
		return kept, int64(rows) * p.selection.charge, true
	}
	if x := p.logic.bytes; x != nil && x.input == nil && (x.second != nil || x.atom.kind == atomLikePrefix || x.atom.kind == atomLikeContains) {
		r := &l.regions[x.atom.col]
		if r.codes == nil {
			kept, extra := x.selectPlain(r, first, rows, match)
			return kept, int64(rows)*p.logic.charge + extra, true
		}
	}
	b := predicateBatch{regions: l.regions, first: first, rows: rows, wide: p.wide}
	if b.wide != nil {
		b.wide.loaded = false
	}
	if p.native != nil {
		p.native.load(l, first, rows)
		b.native = &p.native.batch
	}
	var active [4]uint64
	selectionWords(&active, nil, rows, false)
	result := p.logic.eval(&b, &active, rows)
	if b.failed {
		return 0, 0, false
	}
	count := selectedCount(&result.yes)
	if count != 0 {
		for i, word := range result.yes {
			binary.BigEndian.PutUint64(match[8*i:], word)
		}
	}
	if b.native != nil {
		b.charge += b.native.extra
	}
	return count, b.charge, true
}

func (p *leafPredicate) eval(b *predicateBatch, active *[4]uint64, count int) leafTruth {
	b.charge += int64(count) * p.charge
	if b.perRow != nil {
		for j, word := range active {
			for ; word != 0; word &= word - 1 {
				b.perRow[64*j+63-bits.TrailingZeros64(word)] += p.charge
			}
		}
	}
	if p.boolean != nil {
		var result leafTruth
		c := p.boolean.eval(b.native, active)
		if c == nil {
			b.failed = true
			return result
		}
		for j, w := range active {
			present := w &^ binary.BigEndian.Uint64(c.nulls[8*j:])
			result.yes[j], result.no[j] = present&c.truth[j], present&^c.truth[j]
		}
		return result
	}
	if p.computed != nil {
		return p.computed.eval(b, active, p.negated)
	}
	switch p.kind {
	case reAnd, reOr:
		left := p.left.eval(b, active, count)
		// A WHERE conjunction can pass the true positions straight
		// through. In value contexts UNKNOWN must reach the right side.
		next := left.yes
		if !p.filterAnd {
			skip := &left.no
			if p.kind == reOr {
				skip = &left.yes
			}
			for i, word := range active {
				next[i] = word &^ skip[i]
			}
		}
		n := selectedCount(&next)
		if n == 0 {
			return left
		}
		right := p.right.eval(b, &next, n)
		if p.filterAnd {
			// Only TRUE can survive, including at a parent filter AND.
			return right
		}
		for i := range active {
			if p.kind == reAnd {
				left.yes[i] &= right.yes[i]
				left.no[i] |= right.no[i]
			} else {
				left.yes[i] |= right.yes[i]
				left.no[i] &= right.no[i]
			}
		}
		return left
	case reNot:
		x := p.left.eval(b, active, count)
		return leafTruth{yes: x.no, no: x.yes}
	default:
		if p.bytes != nil {
			return p.bytes.eval(b, active)
		}
		return p.numeric(b, active)
	}
}

func (p *leafPredicate) numeric(b *predicateBatch, active *[4]uint64) leafTruth {
	r := &b.regions[p.column]
	var result leafTruth
	if r.elided {
		for i, word := range active {
			at := b.first + 64*i
			in := word & (uint64(math.MaxUint64) >> max(0, p.keyFirst-at))
			in &^= uint64(math.MaxUint64) >> max(0, p.keyEnd-at)
			if p.negated {
				in = word &^ in
			}
			result.yes[i], result.no[i] = in, word&^in
		}
		return result
	}
	var match [32]byte
	if p.kind == reCompare {
		if p.floating {
			r.matchFloat(b.first, b.rows, p.test, &match)
		} else if w := b.wide; w != nil && w.column == p.column {
			if !w.loaded {
				r.unpack64(b.first, b.first+b.rows, &w.values)
				w.loaded = true
			}
			matchWide(w.values[:b.rows], p.test, &match)
		} else {
			r.matchInteger(b.first, b.rows, p.test, &match)
		}
	}
	for i, word := range active {
		if word == 0 {
			continue
		}
		missing := leafBitmapWord(r.bitmap, b.first+64*i)
		present := word &^ missing
		if p.kind == reIsNull {
			result.yes[i], result.no[i] = word&missing, present
			if p.negated {
				result.yes[i], result.no[i] = result.no[i], result.yes[i]
			}
		} else {
			hit := binary.BigEndian.Uint64(match[8*i:])
			result.yes[i], result.no[i] = present&hit, present&^hit
		}
	}
	return result
}
