package jed

import (
	"cmp"
	"encoding/binary"
)

// A direct byte or bit count can be compared using the record header
// alone (packed-leaf.md §11). Keep the full signed integer threshold,
// even for a reversed comparison. NULL never passes a comparison.
type lengthTest struct {
	col             int
	op              binaryOp
	bits            bool
	threshold, cost int64
}

func bindLengthTest(e *rExpr, types []colType, mask []bool, env *evalEnv) *lengthTest {
	if e.kreg != nil || e.collation != nil {
		return nil
	}
	length, bound, op := e.lhs, e.rhs, e.op
	if length.kind != reScalarFunc {
		length, bound, op = bound, length, flipCompare(op)
	}
	if length.kind != reScalarFunc {
		return nil
	}
	arg := length.metadataArg()
	if arg == nil || arg.index < 0 || arg.index >= len(types) || arg.index >= len(mask) ||
		!mask[arg.index] || !length.readsMetadata(types[arg.index]) {
		return nil
	}
	// Bind once per execution. Leave failing conversions and non-integral
	// comparisons to ordinary evaluation, including their short circuits.
	if bound.kind != reConstInt && (env == nil || env.params == nil || !simpleIntegerOperand(bound, env.params)) {
		return nil
	}
	m := newMeter()
	v, err := bound.eval(nil, env, m)
	if err != nil || v.kind != ValInt {
		return nil
	}
	return &lengthTest{
		col: arg.index, op: op, bits: length.sfunc == sfBitLength,
		threshold: v.num, cost: operatorCost(e.op.catalogName()) + costs.OperatorEval + m.Accrued,
	}
}

func (t *lengthTest) matches(size int64) bool {
	if t.bits {
		size *= 8
	}
	return size >= 0 && typedMatch(t.op, cmp.Compare(size, t.threshold))
}

// A zero-length slot denotes NULL. The empty string still has a tag.
// Only accept complete, correctly framed spans. The normal lazy reader
// owns errors, including invalid encrypted pointers and malformed tags.
func stringSpanLength(span []byte, cap pageCap) (int64, bool) {
	if len(span) == 0 {
		return -1, true
	}
	switch span[0] {
	case tagInlineBare:
		return int64(len(span) - 1), true
	case tagInlineComp:
		if len(span) >= inlineCompOverhead && len(span)-inlineCompOverhead == int(binary.BigEndian.Uint16(span[5:])) {
			return int64(binary.BigEndian.Uint32(span[1:])), true
		}
	case tagExternal:
		if len(span) == externalPtrLen+cap.tag && binary.BigEndian.Uint32(span[1:]) != 0 {
			return int64(binary.BigEndian.Uint32(span[5:])), true
		}
	case tagExternalComp:
		if len(span) == externalCompPtrLen+cap.tag && binary.BigEndian.Uint32(span[1:]) != 0 {
			return int64(binary.BigEndian.Uint32(span[9:])), true
		}
	}
	return 0, false
}

func (p *packedLeaf) stringLength(i, col int) (int64, bool) {
	span, err := p.dirs.value(col, i, nil)
	if err != nil {
		return 0, false
	}
	return stringSpanLength(span, p.cap)
}

// A row reaching a conjunction always pays its AND before the left
// comparison. Its right operand contributes only if the left passed.
// Store each connective's cost on the first comparison in its subtree.
func (p *spanPred) appendLengths(tests []lengthTest, col int, prefix int64) ([]lengthTest, bool) {
	switch p.kind {
	case spanPredAnd:
		left, ok := p.lhs.appendLengths(tests, col, prefix+operatorCost("and"))
		if ok {
			return p.rhs.appendLengths(left, col, 0)
		}
	case spanPredLength:
		// Bound work between the global 256-row checkpoints (§11).
		if p.length.col == col && len(tests) < 8 {
			t := *p.length
			t.cost += prefix
			return append(tests, t), true
		}
	}
	return nil, false
}

func (f *laneFilter) lengthCounts(specs []aggSpec, cols []int) []lengthTest {
	if f == nil || f.span == nil || len(cols) != 1 {
		return nil
	}
	col := cols[0]
	for i := range specs {
		s := &specs[i] // vectorizedSpecEligible already ruled out DISTINCT, ORDER BY and FILTER.
		// A passing row necessarily contains a non-NULL string.
		if s.plan != planCountStar && !(s.plan == planCount && s.operand.kind == reColumn && s.operand.index == col) {
			return nil
		}
	}
	tests, _ := f.span.appendLengths(nil, col, 0)
	return tests
}

// Read the span once for all comparisons and for the logical scan
// units. A malformed or unsupported record starts the ordinary path
// at precisely that record, before its first comparison.
func countLengths(p *packedLeaf, tests []lengthTest, first, end int) (next, kept, pages, slabs int, cost int64) {
	col := tests[0].col
rows:
	for next = first; next < end; next++ {
		span, err := p.dirs.value(col, next, nil)
		if err != nil {
			break
		}
		size, ok := stringSpanLength(span, p.cap)
		if !ok {
			break
		}
		if len(span) != 0 && span[0] != tagInlineBare {
			spanScanUnits(span, p.cap, &pages, &slabs)
		}
		for j := range tests {
			cost += tests[j].cost
			if !tests[j].matches(size) {
				continue rows
			}
		}
		kept++
	}
	return
}
