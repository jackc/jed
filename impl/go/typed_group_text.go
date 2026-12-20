package jed

import (
	"math/bits"
	"strconv"
)

// Share small UTF-8 keys in a block. Published spans cannot grow into
// the next key. An empty result is a present, zero-length span.
type groupTextBuffer struct {
	free []byte
}

func (t *groupTextBuffer) reserve(n int) {
	if len(t.free) < n {
		t.free = make([]byte, max(n, 16*typedBatchRows))
	}
}

func (t *groupTextBuffer) take(n int) []byte {
	span := t.free[:n:n]
	t.free = t.free[n:]
	return span
}

func (t *groupTextBuffer) store(s string) []byte {
	if len(s) == 0 || len(s) > 1024 {
		return []byte(s)
	}
	t.reserve(len(s))
	b := t.take(len(s))
	copy(b, s)
	return b
}

func (t *groupTextBuffer) integer(v int64) []byte {
	// An int64 occupies at most twenty bytes, including the sign.
	t.reserve(20)
	b := strconv.AppendInt(t.free[:0], v, 10)
	return t.take(len(b))
}

// Steps are in child-before-parent order. Numeric children use the usual
// expression program. Text results live only until the next window.
type groupTextProgram struct {
	steps   []groupTextStep
	scratch [16 * typedBatchRows]byte
	payload int64 // final expression payloads for the decorated input spool
}

type groupTextStep struct {
	expr        *rExpr
	left, right *typedExpr
	slot        int
	key         bool
	growth      bool
	properties  *propertyTable
}

func groupTextExpression(e *rExpr) bool {
	return e.kind == reCast && e.result.IsText() && e.kreg == nil && e.varchar == nil ||
		e.kind == reCasing || e.kind == reScalarFunc && e.sfunc == sfTextConcat
}

func (p *groupTextProgram) bind(program *typedExpressions, e *rExpr, types []colType, env *evalEnv) *typedExpr {
	if e.kind == reColumn && leafTextKey(&types[e.index]) {
		return program.input(e.index, layoutVarbytes)
	}
	if e.kind == reConstText && len(e.cText) <= groupTextScratchLimit {
		x := program.add(layoutVarbytes)
		if x != nil {
			c := &program.batch.columns[x.slot]
			c.resetText(0)
			v := []byte(e.cText)
			for i := range c.text {
				c.text[i] = v
			}
		}
		return x
	}
	if !groupTextExpression(e) {
		return nil
	}
	x := program.add(layoutVarbytes)
	if x == nil {
		return nil
	}
	step := groupTextStep{expr: e, slot: x.slot}
	switch e.kind {
	case reCast:
		step.left = program.bind(e.operand, types, env)
	case reCasing:
		if env != nil {
			step.properties = env.exec.session.env.propertyTable()
		}
		step.left = p.bind(program, e.operand, types, env)
	case reScalarFunc:
		step.left = p.bind(program, e.sargs[0], types, env)
		step.right = p.bind(program, e.sargs[1], types, env)
		if step.right == nil {
			return nil
		}
		step.growth = !allConstant(e.sargs)
		x.cost = step.right.cost
	}
	if step.left == nil {
		return nil
	}
	x.cost += costs.OperatorEval + step.left.cost
	program.batch.columns[x.slot].resetText(0)
	p.steps = append(p.steps, step)
	return x
}

// Bound speculative expansion across all intermediate and final slots.
// A decline replays the ordinary evaluator before publishing this window.
const groupTextScratchLimit = 64 << 10

func (p *groupTextProgram) evaluate(b *typedBatch, active *[4]uint64, leaf *paxLeaf, first int) bool {
	buf := groupTextBuffer{free: p.scratch[:]}
	left := groupTextScratchLimit
	p.payload = 0
	for j := range p.steps {
		s := &p.steps[j]
		a := s.left.eval(b, active)
		if a == nil {
			return false
		}
		var rhs *batchColumn
		if s.right != nil {
			rhs = s.right.eval(b, active)
			if rhs == nil {
				return false
			}
		}
		out := &b.columns[s.slot]
		clear(out.nulls[:])
		clear(out.text[:]) // inactive positions must release any previous overflow buffers
		// A dictionary code identifies the argument of a direct case
		// conversion. Its first selected span lives until this window ends.
		var codes []byte
		var seen [256]uint16
		if leaf != nil && s.expr.kind == reCasing && s.expr.operand.kind == reColumn {
			codes = leaf.regions[s.expr.operand.index].codes
		}
		start := left
		for w, word := range active {
			for live := bits.Reverse64(word); live != 0; live &= live - 1 {
				i := 64*w + bits.TrailingZeros64(live)
				if a.missing(i) || rhs != nil && rhs.missing(i) {
					out.nulls[i/8] |= 0x80 >> (i % 8)
					continue
				}
				var span []byte
				switch s.expr.kind {
				case reCast:
					if layoutClasses[a.class].integer {
						span = buf.integer(a.integer(i))
					} else {
						// The scalar renderer preserves float precision, special
						// values and signed zero, as well as Boolean spelling.
						span = buf.store(a.value(i).String())
					}
				case reCasing:
					if codes != nil {
						code := codes[first+i]
						if prev := seen[code]; prev != 0 {
							span = out.text[prev-1]
							break
						}
						seen[code] = uint16(i + 1)
					}
					v := a.text[i]
					if len(v) > left {
						return false
					}
					if s.properties != nil {
						span = buf.store(foldCase(string(v), s.expr.casingUpper, s.properties))
					} else {
						buf.reserve(len(v))
						span = buf.take(len(v))
						for j, c := range v {
							span[j] = byte(asciiFold(rune(c), s.expr.casingUpper))
						}
					}
				case reScalarFunc:
					x, y := a.text[i], rhs.text[i]
					if len(x) > left-len(y) {
						return false
					}
					n := len(x) + len(y)
					buf.reserve(n)
					span = buf.take(n)
					copy(span, x)
					copy(span[len(x):], y)
				}
				left -= len(span)
				if left < 0 {
					return false
				}
				out.text[i] = span
			}
		}
		size := int64(start - left)
		if s.key {
			p.payload += size
		}
		if s.growth {
			b.extra += size * costs.ScalarByte
		}
	}
	return true
}
