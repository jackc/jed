package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// Keep the planned tree, including the distinction between the top-level
// WHERE conjunction and an AND whose three-valued result is observable.
type leafLogic32 struct {
	kind        rExprKind
	left, right *leafLogic32
	filterAnd   bool
	column      int
	negated     bool
	test        rangeFold32
	charge      int64
}

// Only bind total, side-effect-free predicates. The sum of all node costs
// bounds a row before execution, including every possible right operand.
func compileLogic32(e *rExpr, types []colType, env *evalEnv, filter bool, bound *int64) *leafLogic32 {
	p := &leafLogic32{kind: e.kind}
	switch e.kind {
	case reAnd, reOr:
		if e.kind == reAnd {
			p.filterAnd = filter
			p.charge = operatorCost("and")
		} else {
			p.charge = operatorCost("or")
		}
		p.left = compileLogic32(e.lhs, types, env, p.filterAnd, bound)
		if p.left == nil {
			return nil
		}
		p.right = compileLogic32(e.rhs, types, env, p.filterAnd, bound)
		if p.right == nil {
			return nil
		}
	case reNot:
		p.charge = operatorCost("not")
		p.left = compileLogic32(e.operand, types, env, false, bound)
		if p.left == nil {
			return nil
		}
	case reIsNull:
		x := e.operand
		if x.kind != reColumn || x.index < 0 || x.index >= len(types) || !leafInt32Type(&types[x.index]) {
			return nil
		}
		p.column, p.negated, p.charge = x.index, e.negated, costs.OperatorEval
	case reCompare:
		c, f, ok := compileComparison32(e, types, env)
		if !ok || !leafInt32Type(&types[c]) {
			return nil
		}
		p.column, p.test, p.charge = c, f, f.charge
	default:
		return nil
	}
	*bound += p.charge
	return p
}

func (p *leafLogic32) eligible(regions []paxRegion) bool {
	if p.left == nil {
		return regions[p.column].canFold32()
	}
	return p.left.eligible(regions) && (p.right == nil || p.right.eligible(regions))
}

// Positions in neither set are UNKNOWN or inactive. Only reached rows
// pay for the node, even if the SIMD comparison covers a full vector.
type leafTruth32 struct {
	yes, no [4]uint64
}

type logicBatch32 struct {
	regions     []paxRegion
	first, rows int
	charge      int64
}

func (p *leafLogic32) selectRows(regions []paxRegion, first, rows int, match *[32]byte) (int, int64) {
	b := logicBatch32{regions: regions, first: first, rows: rows}
	var active [4]uint64
	for i := 0; i < rows; i += 64 {
		active[i/64] = uint64(math.MaxUint64) << (64 - min(64, rows-i))
	}
	result := p.eval(&b, &active, rows)
	count := 0
	for i, word := range result.yes {
		binary.BigEndian.PutUint64(match[8*i:], word)
		count += bits.OnesCount64(word)
	}
	return count, b.charge
}

func (p *leafLogic32) eval(b *logicBatch32, active *[4]uint64, count int) leafTruth32 {
	b.charge += int64(count) * p.charge
	switch p.kind {
	case reAnd, reOr:
		left := p.left.eval(b, active, count)
		var next [4]uint64
		n := 0
		for i, word := range active {
			switch {
			case p.filterAnd:
				next[i] = left.yes[i]
			case p.kind == reAnd:
				next[i] = word &^ left.no[i]
			default:
				next[i] = word &^ left.yes[i]
			}
			n += bits.OnesCount64(next[i])
		}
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
		return leafTruth32{yes: x.no, no: x.yes}
	default:
		return p.atom(b, active)
	}
}

func (p *leafLogic32) atom(b *logicBatch32, active *[4]uint64) leafTruth32 {
	r := &b.regions[p.column]
	var match [32]byte
	if p.kind == reCompare {
		r.matchRows32(b.first, b.rows, p.test, &match)
	}
	var result leafTruth32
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
