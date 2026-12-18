package jed

import (
	"encoding/binary"
	"math/bits"
	"slices"
)

// Computed columns have batch-relative slots. They use the same sign-flipped
// integers, IEEE bits and NULL bitmap as a plain region. Only the reduction
// plan sees the extra ordinals. Record replay uses the original expressions.
type operandBatch struct {
	*leafExpressions
	types        []colType
	results      []paxRegion
	slots        []int // result slot for each general expression
	pairs        []operandPair32
	sources      []*operandInput32
	floatPairs   []floatOperandPair
	floatSources []*floatOperandInput
	charge       int64 // pair operations per selected row
}

func bindLeafOperands(specs []aggSpec, types []colType, env *evalEnv) (*operandBatch, []aggSpec, []colType) {
	specs = slices.Clone(specs)
	extended := slices.Clip(types)
	reads := make([]bool, len(types))
	var exprs []*rExpr
	var copies []int64
	for i := range specs {
		s := &specs[i]
		e := s.operand
		if e == nil || e.kind == reColumn {
			continue
		}
		if s.operandScalar == nil {
			return nil, nil, nil
		}
		ty := *s.operandScalar
		// Limit comparisons on wide projections. Missing a match only
		// computes a second column, with the same evaluation charges.
		start := max(0, len(exprs)-16)
		j := len(exprs) - 1
		for ; j >= start; j-- {
			if extended[len(types)+j].Scalar == ty && rexprEqShifted(e, exprs[j], 0) {
				break
			}
		}
		if j < start {
			j = len(exprs)
			exprs = append(exprs, e)
			copies = append(copies, 0)
			extended = append(extended, colType{Scalar: ty})
		}
		copies[j]++
		s.operand = &rExpr{kind: reColumn, index: len(types) + j}
	}

	b := &operandBatch{types: types, results: make([]paxRegion, len(exprs))}
	var general []*rExpr
	var uses []int64
	sources := make(map[int]*operandInput32)
	input := func(c int) *operandInput32 {
		if sources[c] == nil {
			sources[c] = &operandInput32{col: c}
			b.sources = append(b.sources, sources[c])
		}
		return sources[c]
	}
	floatInputs := make(map[floatInputKey]*floatOperandInput)
	for j, e := range exprs {
		ty := extended[len(types)+j].Scalar
		w := ty.classBodyWidth()
		b.results[j] = paxRegion{width: w, bitmap: make([]byte, 32), body: make([]byte, w*256)}
		if ty == e.result && pairOperand32(e, types) {
			b.pairs = append(b.pairs, operandPair32{op: e.op, left: input(e.lhs.index), right: input(e.rhs.index), out: &b.results[j]})
			b.charge += copies[j] * operatorCost(e.op.catalogName())
			continue
		}
		if ty.IsFloat() && ty == e.result {
			if charge, ok := b.bindFloatPair(e, &b.results[j], floatInputs, env); ok {
				b.charge += copies[j] * charge
				continue
			}
		}
		// Remaining trees must pass bindLeafExpressions' speculative allowlist.
		collectTouched(e, 0, reads)
		general = append(general, e)
		uses = append(uses, copies[j])
		b.slots = append(b.slots, j)
	}
	var cols []int
	for c, read := range reads {
		if read {
			cols = append(cols, c)
		}
	}
	b.leafExpressions = bindLeafExpressions(general, cols, types, env)
	if b.leafExpressions == nil {
		return nil, nil, nil
	}
	b.copies = uses
	return b, specs, extended
}

func (b *operandBatch) bind(l *paxLeaf) bool {
	for _, src := range b.sources {
		if !l.regions[src.col].canFoldInteger() {
			return false
		}
	}
	for _, src := range b.floatSources {
		r := &l.regions[src.col]
		if r.body == nil || r.isFOR || r.width != b.types[src.col].Scalar.classBodyWidth() {
			return false
		}
	}
	return b.leafExpressions.bind(l)
}

func (b *operandBatch) region(regions []paxRegion, c, first, end int) (*paxRegion, int, int) {
	if c < len(regions) {
		return &regions[c], first, end
	}
	return &b.results[c-len(regions)], 0, end - first
}

func (b *operandBatch) prepare(l *paxLeaf, first, end int, selected [4]uint64, kept int, m *costMeter) (int64, bool) {
	charge := b.charge * int64(kept)
	if m.pendingTrips(charge) {
		return 0, false
	}
	for _, src := range b.sources {
		l.regions[src.col].unpack32(first, end, &src.words)
	}
	for j := range b.pairs {
		if !b.pairs[j].compute(l.regions, first, end, selected) {
			return 0, false
		}
	}
	for _, src := range b.floatSources {
		src.load(&l.regions[src.col], first, end)
	}
	for j := range b.floatPairs {
		if !b.floatPairs[j].compute(end-first, selected) {
			return 0, false
		}
	}
	if len(b.slots) == 0 {
		return charge, true
	}
	if !b.begin(l, first, end, m) {
		return 0, false
	}
	for _, j := range b.slots {
		clear(b.results[j].bitmap)
	}
	for at := 0; at < end-first; at += 64 {
		for active := bits.Reverse64(selected[at/64]); active != 0; active &= active - 1 {
			i := at + bits.TrailingZeros64(active)
			if !b.evaluate(l, first, i, b.types) {
				return 0, false
			}
			for j, v := range b.row[len(b.types):] {
				r := &b.results[b.slots[j]]
				if v.kind == ValNull {
					r.bitmap[i/8] |= 0x80 >> (i % 8)
					continue
				}
				word := uint64(v.num)
				if !v.isFloat() {
					word = integerWord(v.num, r.width)
				}
				switch r.width {
				case 2:
					binary.BigEndian.PutUint16(r.body[2*i:], uint16(word))
				case 4:
					binary.BigEndian.PutUint32(r.body[4*i:], uint32(word))
				case 8:
					binary.BigEndian.PutUint64(r.body[8*i:], word)
				}
			}
		}
	}
	return charge + b.probe.Accrued, true
}
