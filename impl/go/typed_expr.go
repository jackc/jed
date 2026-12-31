package jed

import (
	"bytes"
	"cmp"
	"encoding/binary"
	"math"
	"math/bits"
)

// Bound to a single execution. A source shared by several roots is read
// once per window. Limit speculative storage independently of tree depth.
const maxTypedSlots = 64

type typedExpressions struct {
	branchBound  int64 // maximum variable work per row
	nativeInputs bool  // read the bound columns directly, including simple comparisons
	borrowInputs bool  // input payloads supplied by another block
	batch        typedBatch
	inputs       []typedInput
	spanPairs    [][2]int // comparisons whose work depends on two input lengths
}

type typedInput struct {
	column int
	expr   *typedExpr
}

type typedExpr struct {
	text        *typedTextOp
	branch      *typedBranch
	multiplier  *integerMultiplier
	slot        int
	cost        int64 // per reached row, including both children
	divisor     int64 // nonzero for same-width division or remainder proven safe at bind
	result      scalarType
	op          binaryOp
	constant    bool // immutable, non-NULL integer for this execution
	left, right *typedExpr
}

func (p *typedExpressions) add(class layoutClass) *typedExpr {
	return p.addSlot(class, false)
}

func (p *typedExpressions) addSlot(class layoutClass, borrowed bool) *typedExpr {
	n := len(p.batch.columns)
	if n >= maxTypedSlots {
		return nil
	}
	var c batchColumn
	if borrowed || class == layoutVarbytes || class == layoutDecimal {
		c.class = class
	} else if !c.init(class) {
		return nil
	}
	p.batch.columns = append(p.batch.columns, c)
	return &typedExpr{slot: n}
}

func (p *typedExpressions) boundInput(column int) *typedExpr {
	if p != nil {
		for _, in := range p.inputs {
			if in.column == column {
				return in.expr
			}
		}
	}
	return nil
}

func (p *typedExpressions) input(column int, class layoutClass) *typedExpr {
	if x := p.boundInput(column); x != nil {
		return x
	}
	x := p.addSlot(class, p.borrowInputs)
	if x != nil {
		p.inputs = append(p.inputs, typedInput{column, x})
	}
	return x
}

// Decimal expressions have a known scale in scratch. Direct references
// can also forward text or fixed decimals without converting the input.
func (p *typedExpressions) bindProjection(e *rExpr, types []colType, env *evalEnv) *typedExpr {
	if computedText(e) {
		return p.bindText(e, types, env)
	}
	if decimalExpression(e) {
		return p.decimalArithmetic(e, types, env, nil)
	}
	if e.kind == reColumn {
		t := &types[e.index]
		if leafTextKey(t) || typedHostSpan(t) {
			x := p.input(e.index, layoutVarbytes)
			if x != nil {
				p.batch.columns[x.slot].host = t.Host
			}
			return x
		}
		if fixedDecimalColumn(t) {
			x := p.input(e.index, layoutDecimal)
			if x != nil && p.batch.columns[x.slot].i64 == nil {
				p.batch.columns[x.slot].initDecimal(t)
			}
			return x
		}
	}
	return p.bindValue(e, types, env)
}

// Casts, branch results and formatting that expect a built-in value must
// not silently consume a host type's integer representation.
func (p *typedExpressions) bind(e *rExpr, types []colType, env *evalEnv) *typedExpr {
	x := p.bindValue(e, types, env)
	if x != nil && p.batch.columns[x.slot].host != nil {
		return nil
	}
	return x
}

// Registered kernels already carry their checked operation and result
// width. Keep their SQL identity on the slot and use the same arithmetic,
// including the same overflow checks, as the corresponding built-in.
func (p *typedExpressions) bindValue(e *rExpr, types []colType, env *evalEnv) *typedExpr {
	if e.kreg != nil && e.kreg.hostResult != nil {
		h := e.kreg.hostResult
		if !leafIntegerLayout(&colType{Scalar: e.result, Host: h}) {
			return nil
		}
		x := p.bindScalar(e, types, env)
		if x != nil {
			p.batch.columns[x.slot].host = h
		}
		return x
	}
	return p.bindScalar(e, types, env)
}

// A fixed word can be shared by a key, a predicate and a callback. Its
// representation belongs to the source column, not to the first reader.
func (p *typedExpressions) bindColumn(column int, types []colType) *typedExpr {
	t := &types[column]
	class, ok := typedValueLayout(t)
	if !ok || class == layoutVarbytes || class == layoutDecimal {
		return nil
	}
	x := p.input(column, class)
	if x != nil {
		p.batch.columns[x.slot].host = t.Host
	}
	return x
}

func (p *typedExpressions) bindScalar(e *rExpr, types []colType, env *evalEnv) *typedExpr {
	switch e.kind {
	case reColumn:
		return p.bindColumn(e.index, types)
	case reConstBool:
		x := p.add(layoutBool)
		if x != nil && e.cBool {
			for i := range p.batch.columns[x.slot].truth {
				p.batch.columns[x.slot].truth[i] = math.MaxUint64
			}
		}
		return x
	case reAnd, reOr, reNot, reCompare, reIsNull:
		test := p.nativePredicate(e, types, env)
		if test == nil {
			return nil
		}
		x := p.add(layoutBool)
		if x != nil {
			x.branch = &typedBranch{kind: e.kind, predicate: test}
		}
		return x
	case reCase, reCoalesce, reNullIf:
		return p.bindBranch(e, types, env)
	case reArith, reNeg:
		if !e.result.IsInteger() && !e.result.IsFloat() {
			return nil
		}
		layout, _ := e.result.layout()
		x := p.add(layout.class)
		if x == nil {
			return nil
		}
		return p.arithmetic(x, e, types, env, layout.class)
	case reConstInt, reConstHost, reConstFloat32, reConstFloat64, reParam, reCast:
		var v Value
		var cost int64
		var ok bool
		if e.kind == reCast && e.result.IsInteger() && e.castElem == nil && e.kreg == nil &&
			(e.operand.kind == reConstInt || e.operand.kind == reParam) {
			// Retain the per-use cast debit. A failing conversion stays
			// under its original selection and error ordering.
			v, cost, ok = constantOperand(e.operand, env)
			if !ok || v.kind != ValInt || !e.result.InRange(v.num) {
				return p.bindBranch(e, types, env)
			}
			cost += costs.OperatorEval
		} else if e.kind == reCast {
			v, cost, ok = floatOperandConstant(e, env)
			if !ok {
				return p.bindBranch(e, types, env)
			}
		} else {
			v, cost, ok = constantOperand(e, env)
		}
		if !ok {
			return nil
		}
		var class layoutClass
		switch v.kind {
		case ValBool:
			class = layoutBool
		case ValInt:
			class = layoutInt64
			if e.kind == reCast {
				layout, _ := e.result.layout()
				class = layout.class
			}
		case ValHost:
			if !v.hostIsInt() || !leafIntegerLayout(&colType{Scalar: v.hostType().carrier(), Host: v.hostType()}) {
				return nil
			}
			class = v.hostType().class()
		case ValFloat32:
			class = layoutFloat32
		case ValFloat64:
			class = layoutFloat64
		default:
			return nil
		}
		x := p.add(class)
		if x != nil {
			x.cost = cost
			x.constant = layoutClasses[class].integer
			c := &p.batch.columns[x.slot]
			if v.kind == ValHost {
				c.host = v.hostType()
			}
			for i := range typedBatchRows {
				c.put(i, v)
			}
		}
		return x
	}
	return nil
}

// A projection owns a scratch slot for its root. An aggregate already
// has a destination and needs scratch only for its children.
func (p *typedExpressions) arithmetic(x *typedExpr, e *rExpr, types []colType, env *evalEnv, class layoutClass) *typedExpr {
	x.op, x.result = e.op, e.result
	if e.kind == reNeg {
		x.left = p.bindValue(e.operand, types, env)
		x.cost = operatorCost("neg")
	} else {
		x.left = p.bindValue(e.lhs, types, env)
		if x.left == nil {
			return nil
		}
		x.right = p.bindValue(e.rhs, types, env)
		if x.right == nil || !p.compatible(x.right, class) {
			return nil
		}
		x.cost = operatorCost(e.op.catalogName()) + x.right.cost
	}
	if x.left == nil || !p.compatible(x.left, class) {
		return nil
	}
	x.cost += x.left.cost
	p.bindFixedInteger(x, class)
	return x
}

// Only commute a known present, infallible factor. Its cost remains
// in the parent's fixed charge even when the other input is NULL.
func (p *typedExpressions) bindFixedInteger(x *typedExpr, class layoutClass) {
	if x.right == nil || !layoutClasses[class].integer || !x.result.isClass(class) {
		return
	}
	if x.op == opMul && x.left.constant {
		x.left, x.right = x.right, x.left
	}
	if !x.right.constant {
		return
	}
	k := p.batch.columns[x.right.slot].integer(0)
	switch x.op {
	case opMul:
		x.multiplier = bindMultiplier(k, x.result)
	case opDiv, opMod:
		// With a same-width numerator, only zero and -1 can trap.
		if k != -1 && x.result.InRange(k) && p.batch.columns[x.left.slot].class == class {
			x.divisor = k
		}
	}
}

func (p *typedExpressions) compatible(x *typedExpr, result layoutClass) bool {
	class := p.batch.columns[x.slot].class
	if class == layoutBool || result == layoutBool {
		return class == result
	}
	if result == layoutFloat32 {
		return class == layoutFloat32
	}
	return layoutClasses[class].integer == layoutClasses[result].integer
}

// The expression loader and owned projection gather share the same proof
// that the packed payload can be read without a fallible record decoder.
func (l *paxLeaf) acceptsTyped(column int, class layoutClass) bool {
	r := &l.regions[column]
	if class == layoutVarbytes {
		return inlineTextRegion(r, l.dw)
	}
	if class == layoutBool {
		return r.boolRegion()
	}
	if class == layoutDecimal {
		return !r.elided && (r.canFoldInteger() || r.width == 16 && !r.isFOR && r.body != nil)
	}
	if r.width != layoutClasses[class].bodyWidth {
		return false
	}
	if layoutClasses[class].integer {
		return r.elided || r.canFoldInteger()
	}
	return r.body != nil && !r.isFOR && !r.elided
}

// A binary host span has the same framing as text, without UTF-8
// validation. Compressed and deferred bodies still need a record read.
func (l *paxLeaf) acceptsValue(column int, class layoutClass, host *hostTypeEntry) bool {
	if class == layoutVarbytes && host != nil {
		return l.groupSpans(column, &colType{Scalar: carrierVarbytes, Host: host})
	}
	return l.acceptsTyped(column, class)
}

func (p *typedExpressions) accepts(l *paxLeaf) bool {
	for _, in := range p.inputs {
		c := &p.batch.columns[in.expr.slot]
		if !l.acceptsValue(in.column, c.class, c.host) {
			return false
		}
	}
	return true
}

func (p *typedExpressions) load(l *paxLeaf, first, rows int) {
	p.loadMeasured(l, first, rows, nil)
}

func (p *typedExpressions) loadMeasured(l *paxLeaf, first, rows int, coverage *leafCoverage) {
	p.batch.rows = rows
	if p.batch.text != nil {
		p.batch.text.reset(l, first)
	}
	p.batch.extra = 0
	for _, in := range p.inputs {
		c := &p.batch.columns[in.expr.slot]
		r := &l.regions[in.column]
		if c.class == layoutVarbytes {
			clear(c.nulls[:])
			c.resetText(rows)
			for i := range rows {
				c.text[i] = tupleText(r, first+i, l.dw)
				if c.text[i] == nil {
					c.nulls[i/8] |= 0x80 >> (i % 8)
				}
			}
			continue
		}
		// Scratch always starts at slot zero and the consumer masks the
		// tail. Whole words can overwrite the previous batch directly.
		if r.elided {
			clear(c.nulls[:])
		} else {
			for j := 0; j < rows; j += 64 {
				binary.BigEndian.PutUint64(c.nulls[j/8:], leafBitmapWord(r.bitmap, first+j))
			}
		}
		if r.isBits {
			for j := 0; j < rows; j += 64 {
				c.truth[j/64] = leafBitmapWord(r.packed, first+j)
			}
			continue
		}
		c.loadFixed(l, r, first, 0, rows)
		if coverage != nil && layoutClasses[c.class].integer {
			coverage.integerWindow(r, rows)
		}
	}
}

// A primary-key member can straddle the shared prefix. Decode the
// invariant bytes once and read just the remaining bytes of each suffix.
func loadKeyIntegers[T int16 | int32 | int64](l *paxLeaf, r *paxRegion, first int, out []T) {
	at, width := int(r.keyAt), r.width
	shared := min(max(len(l.keyPrefix)-at, 0), width)
	var head uint64
	if shared != 0 {
		head = beUint(l.keyPrefix[at:at+shared]) << (8 * (width - shared))
	}
	sign := uint64(1) << (8*width - 1)
	if shared == width {
		for i := range out {
			out[i] = T(head ^ sign)
		}
		return
	}
	start := max(0, at-len(l.keyPrefix))
	end := start + width - shared
	for i := range out {
		tail := l.suffix(first + i)[start:end]
		out[i] = T((head | beUint(tail)) ^ sign)
	}
}

// Both owned projections and expression scratch consume the same
// sign-flipped integer runs, including patched frame-of-reference offsets.
func (c *batchColumn) loadFixed(l *paxLeaf, r *paxRegion, first, at, rows int) {
	switch c.class {
	case layoutDecimal:
		for i := range rows {
			c.putWords(at+i, r.decimalWords(first+i))
		}
	case layoutBool:
		c.putBool(at, r.body[first] != 0) // single-row byte encoding
	case layoutInt16:
		out := c.i16[at : at+rows]
		if r.elided {
			loadKeyIntegers(l, r, first, out)
			return
		}
		var raw [typedBatchRows]uint16
		r.unpack16(first, first+rows, &raw)
		for i, x := range raw[:rows] {
			out[i] = int16(x) ^ math.MinInt16
		}
	case layoutInt32:
		out := c.i32[at : at+rows]
		if r.elided {
			loadKeyIntegers(l, r, first, out)
			return
		}
		var raw [typedBatchRows]uint32
		r.unpack32(first, first+rows, &raw)
		for i, x := range raw[:rows] {
			out[i] = int32(x) ^ math.MinInt32
		}
	case layoutInt64:
		out := c.i64[at : at+rows]
		if r.elided {
			loadKeyIntegers(l, r, first, out)
			return
		}
		var raw [typedBatchRows]uint64
		r.unpack64(first, first+rows, &raw)
		for i, x := range raw[:rows] {
			out[i] = int64(x) ^ math.MinInt64
		}
	case layoutFloat32:
		r.unpackReal(first, c.f32[at:at+rows])
	case layoutFloat64:
		r.unpackFloats(first, c.f64[at:at+rows])
	}
}

func (c *batchColumn) integer(i int) int64 {
	switch c.class {
	case layoutInt16:
		return int64(c.i16[i])
	case layoutInt32:
		return int64(c.i32[i])
	default:
		return c.i64[i]
	}
}

func (c *batchColumn) number(i int) float64 {
	if c.class == layoutFloat32 {
		return float64(c.f32[i])
	}
	return c.f64[i]
}

func (c *batchColumn) value(i int) Value {
	if c.missing(i) {
		return NullValue()
	}
	switch c.class {
	case layoutBytes:
		return c.binary[i]
	case layoutDecimal:
		return c.decimalValue(i)
	case layoutBool:
		return BoolValue(c.bit(i) != 0)
	case layoutVarbytes:
		if c.host != nil {
			return hostValueOf(c.host, string(c.textAt(i)))
		}
		return TextValue(string(c.textAt(i)))
	case layoutFloat32:
		return Float32Value(c.f32[i])
	case layoutFloat64:
		return Float64Value(c.f64[i])
	default:
		if c.host != nil {
			return hostIntValueOf(c.host, c.integer(i))
		}
		return IntValue(c.integer(i))
	}
}

// A failed probe never publishes a partial result. The ordinary evaluator
// will establish which trap (if any) is visible in scan order.
func (x *typedExpr) eval(b *typedBatch, active *[4]uint64) *batchColumn {
	out := &b.columns[x.slot]
	if x.left == nil && x.branch == nil {
		return out
	}
	return x.evalInto(b, active, out)
}

func (x *typedExpr) evalInto(b *typedBatch, active *[4]uint64, out *batchColumn) *batchColumn {
	if x.branch != nil {
		return x.branch.eval(b, active, out)
	}
	a := x.left.eval(b, active)
	if a == nil {
		return nil
	}
	if x.multiplier != nil {
		out.nulls = a.nulls
		var ok bool
		switch out.class {
		case layoutInt16:
			ok = multiplyColumn(out.i16, a, x.multiplier, active)
		case layoutInt32:
			ok = multiplyColumn(out.i32, a, x.multiplier, active)
		case layoutInt64:
			ok = multiplyColumn(out.i64, a, x.multiplier, active)
		}
		if !ok {
			return nil
		}
		return out
	}
	if x.divisor != 0 {
		out.nulls = a.nulls
		switch out.class {
		case layoutInt16:
			divideColumn(out.i16, a.i16, int16(x.divisor), x.op, active, &a.nulls)
		case layoutInt32:
			divideColumn(out.i32, a.i32, int32(x.divisor), x.op, active, &a.nulls)
		case layoutInt64:
			divideColumn(out.i64, a.i64, x.divisor, x.op, active, &a.nulls)
		}
		return out
	}
	var rhs *batchColumn
	if x.right != nil {
		rhs = x.right.eval(b, active)
		if rhs == nil {
			return nil
		}
	}
	if x.text != nil {
		return x.text.eval(b, active, out, a, rhs)
	}
	if out.class == layoutDecimal {
		return x.evalDecimal(b, active, out, a, rhs)
	}
	if rhs != nil && (out.class == layoutFloat32 || out.class == layoutFloat64) && x.op <= opDiv && selectedCount(active)*8 >= b.rows {
		return x.evalFloatPair(out, a, rhs, b.rows, *active)
	}
	for j, word := range active {
		if word == 0 {
			continue
		}
		missing := binary.BigEndian.Uint64(a.nulls[8*j:])
		if rhs != nil {
			missing |= binary.BigEndian.Uint64(rhs.nulls[8*j:])
		}
		binary.BigEndian.PutUint64(out.nulls[8*j:], missing)
		for live := word &^ missing; live != 0; live &= live - 1 {
			i := 64*j + 63 - bits.TrailingZeros64(live)
			switch out.class {
			case layoutFloat32:
				v := -a.f32[i]
				if rhs != nil {
					var err error
					v, err = float32Op(x.op, a.f32[i], rhs.f32[i])
					if err != nil {
						return nil
					}
				}
				out.f32[i] = v
			case layoutFloat64:
				v := -a.number(i)
				if rhs != nil {
					var err error
					v, err = float64Op(x.op, a.number(i), rhs.number(i))
					if err != nil {
						return nil
					}
				}
				out.f64[i] = v
			default:
				v := a.integer(i)
				if rhs != nil {
					var err error
					v, err = checkedInteger(x.op, v, rhs.integer(i), x.result)
					if err != nil {
						return nil
					}
				} else {
					if v == math.MinInt64 || !x.result.InRange(-v) {
						return nil
					}
					v = -v
				}
				switch out.class {
				case layoutInt16:
					out.i16[i] = int16(v)
				case layoutInt32:
					out.i32[i] = int32(v)
				case layoutInt64:
					out.i64[i] = v
				}
			}
		}
	}
	return out
}

// The inverse image of the result range is a single interval. Division
// truncates toward zero, giving the two inclusive bounds. Avoid MIN/-1.
type integerMultiplier struct {
	factor, low int64
	span        uint64
}

func bindMultiplier(k int64, result scalarType) *integerMultiplier {
	lo, hi := result.Min(), result.Max()
	switch {
	case k == 0:
		lo, hi = math.MinInt64, math.MaxInt64
	case k == -1 && lo == math.MinInt64:
		lo = -hi
	case k > 0:
		lo, hi = lo/k, hi/k
	default:
		lo, hi = hi/k, lo/k
	}
	return &integerMultiplier{k, lo, uint64(hi - lo)}
}

func multiplyColumn[T int16 | int32 | int64](out []T, in *batchColumn, m *integerMultiplier, active *[4]uint64) bool {
	for j, word := range active {
		live := word &^ binary.BigEndian.Uint64(in.nulls[8*j:])
		if live == math.MaxUint64 {
			dst := out[j*64 : j*64+64]
			for i := range dst {
				x := in.integer(j*64 + i)
				if uint64(x-m.low) > m.span {
					return false
				}
				dst[i] = T(x * m.factor)
			}
			continue
		}
		for ; live != 0; live &= live - 1 {
			i := 64*j + 63 - bits.TrailingZeros64(live)
			x := in.integer(i)
			if uint64(x-m.low) > m.span {
				return false
			}
			out[i] = T(x * m.factor)
		}
	}
	return true
}

// Keep the division in the input width. Costs are charged with the
// expression as usual, independently of this choice of arithmetic.
func divideColumn[T int16 | int32 | int64](out, in []T, d T, op binaryOp, active *[4]uint64, nulls *[typedBatchRows / 8]byte) {
	for j, word := range active {
		live := word &^ binary.BigEndian.Uint64(nulls[8*j:])
		if live == math.MaxUint64 {
			x, y := in[64*j:64*j+64], out[64*j:64*j+64]
			if op == opMod {
				for i, n := range x {
					y[i] = n % d
				}
			} else {
				for i, n := range x {
					y[i] = n / d
				}
			}
			continue
		}
		for ; live != 0; live &= live - 1 {
			i := 64*j + 63 - bits.TrailingZeros64(live)
			if op == opMod {
				out[i] = in[i] % d
			} else {
				out[i] = in[i] / d
			}
		}
	}
}

type typedComparison struct {
	left, right *typedExpr
	integer     *wordTest // direct integer input against one bound value
	op          binaryOp
}

func (x *typedComparison) eval(b *predicateBatch, active *[4]uint64, negated bool) leafTruth {
	var result leafTruth
	a := x.left.eval(b.native, active)
	if x.integer != nil {
		return a.matchInteger(*x.integer, b.rows, active)
	}
	var rhs *batchColumn
	if x.right != nil {
		rhs = x.right.eval(b.native, active)
	}
	if a == nil || x.right != nil && rhs == nil {
		b.failed = true
		return result
	}
	if rhs != nil && (a.class == layoutDecimal || rhs.class == layoutDecimal) {
		return x.evalDecimal(b, active, a, rhs)
	}
	for j, word := range active {
		if word == 0 {
			continue
		}
		missing := binary.BigEndian.Uint64(a.nulls[8*j:])
		if rhs == nil {
			result.yes[j], result.no[j] = word&missing, word&^missing
			if negated {
				result.yes[j], result.no[j] = result.no[j], result.yes[j]
			}
			continue
		}
		present := word &^ (missing | binary.BigEndian.Uint64(rhs.nulls[8*j:]))
		if a.class == layoutBool {
			l, r := a.truth[j], rhs.truth[j]
			var yes uint64
			if typedMatch(x.op, 0) {
				yes |= ^(l ^ r)
			}
			if typedMatch(x.op, -1) {
				yes |= r &^ l
			}
			if typedMatch(x.op, 1) {
				yes |= l &^ r
			}
			result.yes[j], result.no[j] = present&yes, present&^yes
			continue
		}
		for live := present; live != 0; live &= live - 1 {
			i := 64*j + 63 - bits.TrailingZeros64(live)
			// Keep the same ordering as batchColumn.compare. Go does not
			// inline that general two-position call in this hot loop.
			var order int
			if a.class == layoutVarbytes {
				l, r := a.textAt(i), rhs.textAt(i)
				order = bytes.Compare(l, r)
				var width int
				if a.host != nil {
					width = min(len(l), len(r))
				} else if order == 0 {
					width = textCodePoints(l)
				} else {
					width = textCompareWidth(l, r, nil)
				}
				extra := costs.VarlenCompare * int64(max(0, width-1))
				b.charge += extra
				if b.perRow != nil {
					b.perRow[i] += extra
				}
			} else if layoutClasses[a.class].integer {
				order = cmp.Compare(a.integer(i), rhs.integer(i))
			} else {
				order = floatTotalCmp(a.number(i), rhs.number(i))
			}
			if typedMatch(x.op, order) {
				result.yes[j] |= live & -live
			}
		}
		result.no[j] = present &^ result.yes[j]
	}
	return result
}

func typedMatch(op binaryOp, order int) bool {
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
	default:
		return order >= 0
	}
}

// Span storage alone does not imply bytewise ordering. Require the
// registered comparison capability as well as the native reader.
func typedSpanPair(a, b *colType) bool {
	if a.Host == nil {
		return leafTextKey(a) && leafTextKey(b)
	}
	return a.Host == b.Host && typedHostSpan(a) && typedHostSpan(b) && leafBinaryKey(a) && leafBinaryKey(b)
}

func (p *leafPredicate) bindComputed(program *typedExpressions, e *rExpr, types []colType, env *evalEnv) bool {
	x := &typedComparison{op: e.op}
	switch e.kind {
	case reIsNull:
		// Every native column already has a NULL bitmap, including text.
		x.left = program.bindProjection(e.operand, types, env)
		p.charge, p.negated = costs.OperatorEval, e.negated
	case reCompare:
		// A native column can use the same signed comparison as its
		// packed representation. Keep only the bound value, without a
		// repeated right-hand column. Other expressions still bind below.
		if program.nativeInputs {
			if c, f, ok := compileWordComparison(e, types, env); ok && !leafFloatType(&types[c]) {
				col := e.lhs
				if col.kind != reColumn {
					col = e.rhs
				}
				x.left = program.bindValue(col, types, env)
				p.test, p.charge = f, f.charge
				x.integer = &p.test
				break
			}
		}
		// Compare the original bodies. Text charges code points and
		// registered byte spans charge bytes, including embedded zeros.
		if program.nativeInputs && e.lhs.kind == reColumn && e.rhs.kind == reColumn &&
			typedSpanPair(&types[e.lhs.index], &types[e.rhs.index]) {
			x.left = program.bindProjection(e.lhs, types, env)
			x.right = program.bindProjection(e.rhs, types, env)
			if x.right == nil {
				return false
			}
			program.spanPairs = append(program.spanPairs, [2]int{e.lhs.index, e.rhs.index})
			p.charge = operatorCost(e.op.catalogName())
			break
		}
		x.left = program.bindValue(e.lhs, types, env)
		x.right = program.bindValue(e.rhs, types, env)
		if x.left == nil || x.right == nil {
			return false
		}
		cols := program.batch.columns
		left, right := cols[x.left.slot].class, cols[x.right.slot].class
		if (left == layoutBool) != (right == layoutBool) || layoutClasses[left].integer != layoutClasses[right].integer {
			return false
		}
		p.charge = operatorCost(e.op.catalogName()) + x.right.cost
	default:
		return false
	}
	if x.left == nil {
		return false
	}
	p.charge += x.left.cost
	p.computed = x
	return true
}

// Both slots must be present. Key ordering handles NULL placement separately.
func (a *batchColumn) compare(i int, b *batchColumn, j int) int {
	if a.class == layoutDecimal {
		if a.decimals != nil {
			return a.decimals[i].Cmp(b.decimals[j])
		}
		// Fixed slots within a column always share a scale.
		return compareSlotWords(a.words(i), b.words(j))
	}
	if a.class == layoutBool {
		return cmp.Compare(a.bit(i), b.bit(j))
	}
	if a.class == layoutVarbytes {
		return bytes.Compare(a.textAt(i), b.textAt(j))
	}
	if layoutClasses[a.class].integer {
		return cmp.Compare(a.integer(i), b.integer(j))
	}
	return floatTotalCmp(a.number(i), b.number(j))
}
