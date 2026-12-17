package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// Keep the planned tree, including the distinction between the top-level
// WHERE conjunction and an AND whose three-valued result is observable.
type leafPredicate struct {
	kind        rExprKind
	left, right *leafPredicate
	filterAnd   bool
	column      int
	negated     bool
	test        rangeFold32
	bytes       *leafBytes
	charge      int64
}

// Only bind total, side-effect-free predicates. The sum of all node costs
// bounds a row before execution, including every possible right operand.
func compileLeafPredicate(e *rExpr, types []colType, mask []bool, env *evalEnv, filter bool, bound *int64) *leafPredicate {
	p := &leafPredicate{kind: e.kind}
	switch e.kind {
	case reAnd, reOr:
		if e.kind == reAnd {
			p.filterAnd = filter
			p.charge = operatorCost("and")
		} else {
			p.charge = operatorCost("or")
		}
		p.left = compileLeafPredicate(e.lhs, types, mask, env, p.filterAnd, bound)
		if p.left == nil {
			return nil
		}
		p.right = compileLeafPredicate(e.rhs, types, mask, env, p.filterAnd, bound)
		if p.right == nil {
			return nil
		}
	case reNot:
		p.charge = operatorCost("not")
		p.left = compileLeafPredicate(e.operand, types, mask, env, false, bound)
		if p.left == nil {
			return nil
		}
	case reIsNull, reCompare, reLike:
		if e.kind == reCompare {
			if e.collation != nil {
				return nil
			}
			if c, f, ok := compileComparison32(e, types, env); ok {
				p.column, p.test, p.charge = c, f, f.charge
				break
			}
		}
		a := compileSpanAtom(e, types, mask, env)
		if a == nil {
			return nil
		}
		p.column, p.negated, p.charge = a.col, a.negated, costs.OperatorEval
		t := &types[a.col]
		if a.kind == atomNullTest && leafInt32Type(t) {
			break
		}
		if !stringPayload(*t) || !t.Scalar.isClass(layoutVarbytes) {
			return nil
		}
		p.bytes = &leafBytes{atom: a}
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
	if p.left != nil {
		return p.left.bind(l) && (p.right == nil || p.right.bind(l))
	}
	if p.bytes != nil {
		return p.bytes.bind(&l.regions[p.column], l.dw)
	}
	return l.regions[p.column].canFold32()
}

// Positions in neither set are UNKNOWN or inactive. Only reached rows
// pay for the node, even if the SIMD comparison covers a full vector.
type leafTruth struct {
	yes, no [4]uint64
}

type predicateBatch struct {
	regions     []paxRegion
	first, rows int
	charge      int64
}

func selectedCount(words *[4]uint64) int {
	return bits.OnesCount64(words[0]) + bits.OnesCount64(words[1]) +
		bits.OnesCount64(words[2]) + bits.OnesCount64(words[3])
}

// Both grouped and ungrouped folds use this selection unless a single
// integer test is already producing it while reducing its own values.
// Return the cost separately so grouping can still decline the batch.
// The caller supplies a zeroed bitmap.
func (p *leafPlan32) selectRows(regions []paxRegion, first, rows int, match *[32]byte) (int, int64) {
	if p.logic == nil {
		if !p.selection.filtered {
			return rows, 0
		}
		c := crossLeaf32{filter: &regions[p.predicate]}
		kept, _ := c.selectRows(first, rows, p.selection, nil, match)
		return kept, int64(rows) * p.selection.charge
	}
	b := predicateBatch{regions: regions, first: first, rows: rows}
	var active [4]uint64
	for i := 0; i < rows; i += 64 {
		active[i/64] = uint64(math.MaxUint64) << (64 - min(64, rows-i))
	}
	result := p.logic.eval(&b, &active, rows)
	count := selectedCount(&result.yes)
	if count != 0 {
		for i, word := range result.yes {
			binary.BigEndian.PutUint64(match[8*i:], word)
		}
	}
	return count, b.charge
}

func (p *leafPredicate) eval(b *predicateBatch, active *[4]uint64, count int) leafTruth {
	b.charge += int64(count) * p.charge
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
		return p.integer(b, active)
	}
}

func (p *leafPredicate) integer(b *predicateBatch, active *[4]uint64) leafTruth {
	r := &b.regions[p.column]
	var match [32]byte
	if p.kind == reCompare {
		r.matchRows32(b.first, b.rows, p.test, &match)
	}
	var result leafTruth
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
