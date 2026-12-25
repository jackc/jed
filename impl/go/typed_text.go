package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
	"strconv"
	"unicode/utf8"
)

// Inputs are validated UTF-8. A continuation byte has high bits 10.
// Count those bits a word at a time without decoding or copying.
func textCodePoints(v []byte) int {
	n := len(v)
	for len(v) >= 8 {
		w := binary.LittleEndian.Uint64(v)
		n -= bits.OnesCount64((w &^ (w << 1)) & 0x8080808080808080)
		v = v[8:]
	}
	if len(v) >= 4 {
		w := binary.LittleEndian.Uint32(v)
		n -= bits.OnesCount32((w &^ (w << 1)) & 0x80808080)
		v = v[4:]
	}
	for _, b := range v {
		if b&0xc0 == 0x80 {
			n--
		}
	}
	return n
}

// A whole-table fold caches its winner's exact count. Predicates and
// grouped folds pass nil and count the shorter byte span first.
func textCompareWidth(cur, v []byte, cached *int) int {
	if cached == nil && len(v) < len(cur) {
		cur, v = v, cur
	}
	if len(v) <= len(cur)/4 {
		return textCodePoints(v)
	}
	var n int
	if cached != nil && *cached >= 0 {
		n = *cached
	} else {
		n = textCodePoints(cur)
		if cached != nil {
			*cached = n
		}
	}
	if n <= len(v)/4 {
		return n
	}
	return min(n, textCodePoints(v))
}

const maxBufferedText = 1024

// Share small UTF-8 values in a block. Published spans cannot grow into
// the next key. An empty result is a present, zero-length span.
type textBuffer struct {
	free  []byte
	reuse []byte // only expression windows can rewind their storage
}

func (t *textBuffer) reserve(n int) {
	if len(t.free) >= n && t.free != nil {
		return
	}
	if t.reuse == nil || len(t.reuse) == textScratchLimit || n > textScratchLimit {
		// Owned text keeps its blocks. A numeric formatter can also
		// request more room than its final digits need at the limit.
		t.free = make([]byte, max(n, 16*typedBatchRows))
		return
	}
	// Earlier spans still point into the previous block. Start a fresh
	// one now and use it from the beginning on subsequent windows.
	t.reuse = make([]byte, min(textScratchLimit, max(n, 2*len(t.reuse))))
	t.free = t.reuse
}

func (t *textBuffer) take(n int) []byte {
	span := t.free[:n:n]
	t.free = t.free[n:]
	return span
}

func (t *textBuffer) store(s string) []byte {
	if len(s) == 0 || len(s) > maxBufferedText && t.reuse == nil {
		return []byte(s)
	}
	t.reserve(len(s))
	b := t.take(len(s))
	copy(b, s)
	return b
}

func (t *textBuffer) integer(v int64) []byte {
	// An int64 occupies at most twenty bytes, including the sign.
	t.reserve(20)
	b := strconv.AppendInt(t.free[:0], v, 10)
	return t.take(len(b))
}

// A batch may have several expression roots, including a filter evaluated
// before projection. All their spans live until the next input window.
const textScratchLimit = 64 << 10

type textWindow struct {
	textBuffer
	scratch [16 * typedBatchRows]byte
	left    int
	leaf    *paxLeaf
	first   int
}

func (w *textWindow) reset(leaf *paxLeaf, first int) {
	w.leaf, w.first = leaf, first
	w.left = textScratchLimit
	if w.reuse == nil {
		w.reuse = w.scratch[:]
	}
	w.free = w.reuse
}

type typedTextOp struct {
	expr       *rExpr
	skip, take int64
	properties *propertyTable
	growth     bool
	payload    int64 // bytes of this result alone, excluding intermediate slots
}

// Bind positional substr only for a plain text input and infallible
// integer bounds. Clip in code points before converting to byte offsets.
func (program *typedExpressions) bindSubstringKey(e *rExpr, types []colType) *typedExpr {
	a := e.sargs
	if len(a) < 2 || len(a) > 3 || a[0].kind != reColumn || !leafTextKey(&types[a[0].index]) || a[1].kind != reConstInt {
		return nil
	}
	start := a[1].cInt
	from, to := max(start, 1), int64(math.MaxInt64)
	if len(a) == 3 {
		if a[2].kind != reConstInt || a[2].cInt < 0 {
			return nil
		}
		to = satAddInt64(start, a[2].cInt)
	}
	input := program.input(a[0].index, layoutVarbytes)
	if input == nil {
		return nil
	}
	x := program.add(layoutVarbytes)
	if x == nil {
		return nil
	}
	x.left = input
	x.cost = costs.OperatorEval
	x.text = &typedTextOp{expr: e, skip: from - 1, take: max(from, to) - from}
	program.batch.columns[x.slot].resetText(0)
	if program.batch.text == nil {
		program.batch.text = new(textWindow)
	}
	return x
}

// The input is validated UTF-8. Stop at the requested boundary, even
// when the rest of the column value is very large.
func textOffset(v []byte, points int64) int {
	if points >= int64(len(v)) {
		return len(v)
	}
	i := 0
	for ; i < len(v) && points > 0; points-- {
		i++
		for i < len(v) && !utf8.RuneStart(v[i]) {
			i++
		}
	}
	return i
}

func computedText(e *rExpr) bool {
	return e.kind == reCast && e.result.IsText() && e.kreg == nil && e.varchar == nil ||
		e.kind == reCasing || e.kind == reScalarFunc && e.sfunc == sfTextConcat
}

func (program *typedExpressions) bindText(e *rExpr, types []colType, env *evalEnv) *typedExpr {
	if e.kind == reColumn && leafTextKey(&types[e.index]) {
		return program.input(e.index, layoutVarbytes)
	}
	if e.kind == reConstText || e.kind == reParam {
		v, cost, ok := constantOperand(e, env)
		if !ok || v.kind != ValText || len(v.str()) > textScratchLimit {
			return nil
		}
		x := program.add(layoutVarbytes)
		if x != nil {
			x.cost = cost
			c := &program.batch.columns[x.slot]
			c.resetText(0)
			span := []byte(v.str())
			for i := range c.text {
				c.text[i] = span
			}
		}
		return x
	}
	if !computedText(e) {
		return nil
	}
	x := program.add(layoutVarbytes)
	if x == nil {
		return nil
	}
	x.text = &typedTextOp{expr: e}
	switch e.kind {
	case reCast:
		x.left = program.bind(e.operand, types, env)
	case reCasing:
		if env != nil {
			x.text.properties = env.exec.session.env.propertyTable()
		}
		x.left = program.bindText(e.operand, types, env)
	case reScalarFunc:
		x.left = program.bindText(e.sargs[0], types, env)
		x.right = program.bindText(e.sargs[1], types, env)
		if x.right == nil {
			return nil
		}
		x.text.growth = !allConstant(e.sargs)
		if x.text.growth {
			// Bound the maximum charge even for a streaming cursor under a ceiling.
			program.branchBound += textScratchLimit * costs.ScalarByte
		}
		x.cost = x.right.cost
	}
	if x.left == nil {
		return nil
	}
	x.cost += costs.OperatorEval + x.left.cost
	program.batch.columns[x.slot].resetText(0)
	if program.batch.text == nil {
		program.batch.text = new(textWindow)
	}
	return x
}

// An over-budget window declines before its charges or results are
// published. Each consumer already knows how to replay in SQL order.
func (op *typedTextOp) eval(b *typedBatch, active *[4]uint64, out, a, rhs *batchColumn) *batchColumn {
	w := b.text
	buf := w.textBuffer
	clear(out.nulls[:])
	clear(out.text[:]) // inactive positions must release any previous overflow buffers
	// A dictionary code identifies the argument of a direct case
	// conversion. Its first selected span lives until this window ends.
	var codes []byte
	var seen [256]uint16
	if w.leaf != nil && op.expr.kind == reCasing && op.expr.operand.kind == reColumn {
		codes = w.leaf.regions[op.expr.operand.index].codes
	}
	left := w.left
	for j, word := range active {
		for live := bits.Reverse64(word); live != 0; live &= live - 1 {
			i := 64*j + bits.TrailingZeros64(live)
			if a.missing(i) || rhs != nil && rhs.missing(i) {
				out.nulls[i/8] |= 0x80 >> (i % 8)
				continue
			}
			var span []byte
			switch op.expr.kind {
			case reCast:
				if layoutClasses[a.class].integer {
					span = buf.integer(a.integer(i))
				} else if a.class == layoutBool {
					span = buf.store(strconv.FormatBool(a.bit(i) != 0))
				} else {
					buf.reserve(32)
					width := layoutClasses[a.class].bodyWidth * 8
					v := appendFloatPG(buf.free[:0], a.number(i), width)
					span = buf.take(len(v))
				}
			case reCasing:
				if codes != nil {
					code := codes[w.first+i]
					if prev := seen[code]; prev != 0 {
						span = out.text[prev-1]
						break
					}
					seen[code] = uint16(i + 1)
				}
				v := a.textAt(i)
				if len(v) > left {
					return nil
				}
				if op.properties != nil {
					folded := foldCase(string(v), op.expr.casingUpper, op.properties)
					if len(folded) > left {
						return nil
					}
					span = buf.store(folded)
				} else {
					buf.reserve(len(v))
					span = buf.take(len(v))
					for j, c := range v {
						span[j] = byte(asciiFold(rune(c), op.expr.casingUpper))
					}
				}
			case reScalarFunc:
				if op.expr.sfunc == sfSubstr {
					v := a.textAt(i)
					v = v[textOffset(v, op.skip):]
					span = v[:textOffset(v, op.take)]
					break
				}
				x, y := a.textAt(i), rhs.textAt(i)
				if len(x) > left-len(y) {
					return nil
				}
				n := len(x) + len(y)
				buf.reserve(n)
				span = buf.take(n)
				copy(span, x)
				copy(span[len(x):], y)
			}
			left -= len(span)
			if left < 0 {
				return nil
			}
			out.text[i] = span
			if op.growth && b.perRow != nil {
				b.perRow[i] += costs.ScalarByte * int64(len(span))
			}
		}
	}
	op.payload = int64(w.left - left)
	w.left = left
	w.textBuffer = buf
	if op.growth {
		b.extra += op.payload * costs.ScalarByte
	}
	return out
}
