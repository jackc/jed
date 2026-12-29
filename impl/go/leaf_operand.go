package jed

import (
	"math/bits"
	"slices"
)

// Only the reduction plan sees the extra ordinals. Record replay uses
// the original expressions. Each distinct operand owns one typed column.
type operandBatch struct {
	*leafExpressions
	types        []colType
	batch        typedBlock
	slots        []int // result slot for each general expression
	pairs        []operandPair32
	sources      []*operandInput32
	floatPairs   []floatOperandPair
	floatSources []*floatOperandInput
	formulas     *typedExpressions
	roots        []typedOperand
	charge       int64 // fixed expression charges per selected row
}

type typedOperand struct {
	copies int64
	expr   *typedExpr
	out    *batchColumn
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
		out, ok := s.expressionType()
		if !ok {
			return nil, nil, nil
		}
		ty := out.Scalar
		decimal := ty.isClass(layoutDecimal) && decimalExpression(e)
		text := ty.isClass(layoutVarbytes) && computedText(e)
		if !ty.IsInteger() && !ty.IsFloat() && !decimal && !text {
			return nil, nil, nil
		}
		// Limit comparisons on wide projections. Missing a match only
		// computes a second column, with the same evaluation charges.
		start := max(0, len(exprs)-16)
		j := len(exprs) - 1
		for ; j >= start; j-- {
			if prev := &extended[len(types)+j]; prev.Scalar == ty && prev.Host == out.Host && rexprEqShifted(e, exprs[j], 0) {
				break
			}
		}
		if j < start {
			j = len(exprs)
			exprs = append(exprs, e)
			copies = append(copies, 0)
			if decimal {
				out.DecSlot = 16
			}
			extended = append(extended, out)
		}
		copies[j]++
		s.operand = &rExpr{kind: reColumn, index: len(types) + j}
	}

	batch, ok := newTypedBlock(extended[len(types):])
	if !ok {
		return nil, nil, nil
	}
	b := &operandBatch{types: types, batch: batch}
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
		if ty == e.result && pairOperand32(e, types) {
			b.pairs = append(b.pairs, operandPair32{op: e.op, left: input(e.lhs.index), right: input(e.rhs.index), out: &b.batch.columns[j]})
			b.charge += copies[j] * operatorCost(e.op.catalogName())
			continue
		}
		if ty.IsFloat() && ty == e.result {
			if charge, ok := b.bindFloatPair(e, &b.batch.columns[j], floatInputs, env); ok {
				b.charge += copies[j] * charge
				continue
			}
		}
		numeric := ty == e.result && (e.kind == reArith || e.kind == reNeg ||
			e.kind == reCase || e.kind == reCoalesce || e.kind == reNullIf || e.kind == reCast)
		if numeric || ty.isClass(layoutVarbytes) {
			if b.formulas == nil {
				b.formulas = &typedExpressions{}
			}
			// Commit the slot bindings only for a completely native tree.
			probe := *b.formulas
			out := &b.batch.columns[j]
			var root *typedExpr
			if out.class == layoutVarbytes {
				root = probe.bindText(e, types, env)
				if root == nil {
					return nil, nil, nil
				}
			} else if out.class == layoutDecimal {
				root = probe.decimalArithmetic(e, types, env, out)
				if root == nil {
					return nil, nil, nil
				}
				extended[len(types)+j].DecScale = out.decScale
			} else if e.kind == reArith || e.kind == reNeg {
				root = probe.arithmetic(&typedExpr{}, e, types, env, out.class)
			} else {
				root = probe.bindBranch(e, types, env)
			}
			if root != nil {
				*b.formulas = probe
				b.roots = append(b.roots, typedOperand{copies[j], root, out})
				b.charge += copies[j] * root.cost
				continue
			}
		}
		if ty.isClass(layoutDecimal) {
			return nil, nil, nil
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

// Direct key references share the same input as expressions such as
// SUM(id+v). Bind all inputs before handing column pointers to reductions.
func (b *operandBatch) bindKey(index int) bool {
	class, ok := typedValueLayout(&b.types[index])
	if !ok || !layoutClasses[class].integer {
		return false
	}
	if b.formulas == nil {
		b.formulas = &typedExpressions{}
	}
	x := b.formulas.input(index, class)
	if x == nil {
		return false
	}
	b.formulas.batch.columns[x.slot].host = b.types[index].Host
	return true
}

// Ordinary value regions resolve on each page. Key inputs and computed
// results keep the same backing buffers throughout the scan.
func (b *operandBatch) column(index int) *batchColumn {
	if b == nil {
		return nil
	}
	if index >= len(b.types) {
		return &b.batch.columns[index-len(b.types)]
	}
	if b.types[index].keyAt != 0 {
		if x := b.formulas.boundInput(index); x != nil {
			return &b.formulas.batch.columns[x.slot]
		}
	}
	return nil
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
	return (b.formulas == nil || b.formulas.accepts(l)) && b.leafExpressions.bind(l)
}

func (b *operandBatch) prepare(l *paxLeaf, first, end int, selected [4]uint64, kept int, m *costMeter) (int64, bool) {
	charge := b.charge * int64(kept)
	if m.pendingTrips(charge) {
		return 0, false
	}
	batch := &b.batch
	batch.rows = end - first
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
		if !b.floatPairs[j].compute(batch.rows, selected) {
			return 0, false
		}
	}
	if b.formulas != nil {
		b.formulas.load(l, first, batch.rows)
		for _, root := range b.roots {
			b.formulas.batch.extra = 0
			if root.expr.evalInto(&b.formulas.batch, &selected, root.out) == nil {
				return 0, false
			}
			charge += root.copies * b.formulas.batch.extra
		}
		if m.pendingTrips(charge) {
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
		clear(batch.columns[j].nulls[:])
	}
	for at := 0; at < batch.rows; at += 64 {
		for active := bits.Reverse64(selected[at/64]); active != 0; active &= active - 1 {
			i := at + bits.TrailingZeros64(active)
			if !b.evaluate(l, first, i, b.types) {
				return 0, false
			}
			for j, v := range b.row[len(b.types):] {
				batch.columns[b.slots[j]].put(i, v)
			}
		}
	}
	return charge + b.probe.Accrued, true
}
