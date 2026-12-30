package jed

import (
	"math/bits"
	"strconv"
)

// A packed scan owns its key inputs. Pipeline keys share the reader's
// input slots with the aggregate operands.
type packedGroupKeys struct {
	typedExpressions
	keys     typedGroupKeys
	coverage *leafCoverage
}

func bindPackedGroupKeys(plan *selectPlan, types []colType, env *evalEnv) *packedGroupKeys {
	k := &packedGroupKeys{}
	k.nativeInputs = true
	if !k.keys.bind(&k.typedExpressions, plan, types, env) {
		return nil
	}
	return k
}

type typedGroupKeys struct {
	payload     int64
	roots       []*typedExpr
	cost        int64
	integerText *integerTextIndex
}

// Bind in master key order. A synthetic input index addresses the
// expression list, independently of the aggregate operand slots.
func (k *typedGroupKeys) bind(program *typedExpressions, plan *selectPlan, types []colType, env *evalEnv) bool {
	for _, col := range plan.groupKeys {
		var expr *rExpr
		if col < len(types) {
			if needsHostKey(&types[col]) {
				return false
			}
			expr = &rExpr{kind: reColumn, index: col}
		} else {
			expr = plan.groupExprs[col-len(types)]
		}
		var x *typedExpr
		if expr.kind == reScalarFunc && expr.sfunc == sfSubstr {
			x = program.bindSubstringKey(expr, types)
		} else {
			x = program.bindProjection(expr, types, env)
		}
		if x == nil {
			return false
		}
		k.roots = append(k.roots, x)
		k.cost += x.cost
	}
	return true
}

// A text symbol and up to two 16-bit signed integers fit in a single
// word. Fixed positions let us probe without framing the text each time.
type shortTextIndex struct {
	text, first, second int
	symbols             map[string]uint64
	groups              map[uint64]int
}

func shortTextShape(classes []layoutClass) bool {
	n := 0
	for _, class := range classes {
		if class == layoutVarbytes {
			n++
		} else if !layoutClasses[class].integer {
			return false
		}
	}
	return n == 1 && len(classes) >= 2
}

func newShortTextIndex(classes []layoutClass) *shortTextIndex {
	x := &shortTextIndex{first: -1, second: -1, symbols: make(map[string]uint64), groups: make(map[uint64]int)}
	for j, c := range classes {
		if c == layoutVarbytes {
			x.text = j
		} else if x.first < 0 {
			x.first = j
		} else {
			x.second = j
		}
	}
	return x
}

func (x *shortTextIndex) key(parts []tuplePart, i int) (uint64, int64, bool) {
	a := parts[x.first].column
	if a.missing(i) {
		return 0, 0, false
	}
	n := a.integer(i)
	if int64(int16(n)) != n {
		return 0, 0, false
	}
	packed := uint64(uint16(n))
	if x.second >= 0 {
		b := parts[x.second].column
		if b.missing(i) {
			return 0, 0, false
		}
		v := b.integer(i)
		if int64(int16(v)) != v {
			return 0, 0, false
		}
		packed |= uint64(uint16(v)) << 16
	}
	span := parts[x.text].column.textAt(i)
	if span == nil || len(span) > 16 {
		return 0, 0, false
	}
	code, ok := x.symbols[string(span)]
	if !ok {
		// Once full, decline unseen strings permanently. Never change the
		// code of an admitted component across pages or dictionary changes.
		if len(x.symbols) >= 256 {
			return 0, 0, false
		}
		code = uint64(len(x.symbols)) << 32
		x.symbols[string(span)] = code
	}
	return packed | code, int64(len(span)), true
}

// Admit a candidate exactly once. A tuple's contents alone determine
// its index, so returning to a short key after a wide one is safe.
func (t *tupleGroups) internBatch(i, next int) (int, int64) {
	if t.short != nil {
		if key, size, ok := t.short.key(t.parts, i); ok {
			t.hashUnits = hashWork(size)
			if id, found := t.short.groups[key]; found {
				return id, size
			}
			t.short.groups[key] = next
			return next, size
		}
	}
	size := t.encodeBatch(i)
	if id, found := t.index[string(t.scratch)]; found {
		return id, size
	}
	t.index[string(t.scratch)] = next
	return next, size
}

func (p *groupFold) initBatchIndex(k *typedGroupKeys, b *typedBatch, cols []int) {
	class := b.columns[k.roots[0].slot].class
	if len(cols) > 1 || class == layoutDecimal {
		t := &tupleGroups{cols: cols}
		t.parts = make([]tuplePart, len(cols))
		var classes [3]layoutClass
		if len(cols) <= len(classes) {
			for j, x := range k.roots {
				classes[j] = b.columns[x.slot].class
			}
			t.fixed = newFixedGroupIndex(classes[:len(cols)])
			if t.fixed == nil && shortTextShape(classes[:len(cols)]) {
				t.short = newShortTextIndex(classes[:len(cols)])
			}
		}
		if t.fixed == nil {
			t.index = make(map[string]int)
		}
		p.tuple = t
	} else if class == layoutVarbytes {
		p.text = newTextGroups()
		if h := b.columns[k.roots[0].slot].host; h != nil {
			p.text.binary = &colType{Scalar: h.carrier(), Host: h}
		}
		k.integerText = bindIntegerTextIndex(k.roots[0], b)
	} else {
		p.wordClass, p.wordKey = class, true
		p.wordHost = b.columns[k.roots[0].slot].host
	}
}

// The ordinary decimal rendering is injective, even with a fixed prefix
// or suffix. Use the integer in place of the text hash table, retaining
// the final text for ordering, spill and output. A parameter is fixed for
// the lifetime of the typed program.
type integerTextIndex struct {
	input          *typedExpr
	prefix, suffix []byte
}

func bindIntegerTextIndex(x *typedExpr, b *typedBatch) *integerTextIndex {
	var t integerTextIndex
	if x.text != nil && x.text.expr.kind == reScalarFunc && x.text.expr.sfunc == sfTextConcat && x.text.growth {
		e := x.text.expr
		switch {
		case e.sargs[0].kind == reConstText || e.sargs[0].kind == reParam:
			t.prefix = b.columns[x.left.slot].textAt(0)
			x = x.right
		case e.sargs[1].kind == reConstText || e.sargs[1].kind == reParam:
			t.suffix = b.columns[x.right.slot].textAt(0)
			x = x.left
		default:
			return nil
		}
	}
	// bindText already excludes custom and constrained casts.
	if x.text == nil || x.text.expr.kind != reCast || !layoutClasses[b.columns[x.left.slot].class].integer {
		return nil
	}
	t.input = x.left
	return &t
}

func (x *integerTextIndex) render(buf *textBuffer, v int64) []byte {
	if x.prefix == nil && x.suffix == nil {
		return buf.integer(v)
	}
	buf.reserve(len(x.prefix) + 20 + len(x.suffix))
	span := append(buf.free[:0], x.prefix...)
	span = strconv.AppendInt(span, v, 10)
	span = append(span, x.suffix...)
	return buf.take(len(span))
}

func (p *groupFold) probeIntegerText(k *typedGroupKeys, b *typedBatch) bool {
	x, d, t := k.integerText, p.dense, p.text
	src := x.input.eval(b, &d.selected)
	if src == nil {
		return false
	}
	k.payload = 0
	left := b.text.left
	concat := x.prefix != nil || x.suffix != nil
	for j, word := range d.selected {
		for live := bits.Reverse64(word); live != 0; live &= live - 1 {
			i := 64*j + bits.TrailingZeros64(live)
			if src.missing(i) {
				d.ids[i] = p.internText(nil, d.n).id - 1
				continue
			}
			v := src.integer(i)
			next := d.n + p.added
			id := t.integerOrdinal(uint64(v), next)
			if id == next {
				span := x.render(&t.buffer, v)
				t.appendKey(id, span)
				p.keyBytes += int64(len(span))
				p.added++
			}
			d.ids[i] = id
			// Reuse rendering only. Each selected occurrence still pays for
			// its final bytes and consumes the same expression window.
			n := len(t.at(id))
			k.payload += int64(n)
			p.hashCharge += hashWork(int64(n)) * costs.HashKey
			left -= n
			if concat {
				left -= n - len(x.prefix) - len(x.suffix)
				if b.perRow != nil {
					b.perRow[i] += costs.ScalarByte * int64(n)
				}
			}
			if left < 0 {
				return false
			}
		}
	}
	b.text.left = left
	if concat {
		b.extra += costs.ScalarByte * k.payload
	}
	return true
}

func (p *groupFold) evaluateBatchKeys(k *typedGroupKeys, b *typedBatch, active [4]uint64) bool {
	p.dense.selected = active
	p.added, p.keyBytes, p.hashCharge = 0, 0, 0
	// An imported row prefix has already seeded the ordinary byte index.
	if k.integerText != nil && p.dense.prefix == 0 {
		return p.probeIntegerText(k, b)
	}
	return k.evaluate(b, &active) && p.probeBatchKeys(k, b)
}

func (k *typedGroupKeys) evaluate(b *typedBatch, active *[4]uint64) bool {
	k.payload = 0
	for _, x := range k.roots {
		if x.eval(b, active) == nil {
			return false
		}
		if x.text != nil {
			k.payload += x.text.payload
		}
	}
	return true
}

// A recurring, fully selected bucket can go straight from its input to
// the group ordinal. Only provisional ordinals are written. On a miss
// the regular probe handles admission, collisions and representative keys.
func (d *denseGroups) knownBuckets(k *packedGroupKeys) bool {
	if d.slots == nil || d.hash != nil {
		return false
	}
	root := k.keys.roots[0]
	if root.divisor == 0 || root.op != opDiv || len(k.inputs) != 1 || root.left != k.inputs[0].expr {
		return false
	}
	input := &k.batch.columns[root.left.slot]
	if input.class != layoutInt32 || input.nulls != [typedBatchRows / 8]byte{} {
		return false
	}
	divisor := int32(root.divisor)
	for i, n := range input.i32[:k.batch.rows] {
		word := integerWord(int64(n/divisor), 8)
		slot := &d.slots[word&uint64(len(d.slots)-1)]
		if slot.id == 0 || slot.word != word {
			return false
		}
		d.ids[i] = int(slot.id) - 1
	}
	return true
}

// Both readers publish the pending representatives only after the
// complete window fits. The index is retired on a rejected probe.
func (p *groupFold) probeBatchKeys(k *typedGroupKeys, b *typedBatch) bool {
	d := p.dense
	if t := p.tuple; t != nil {
		for j, x := range k.roots {
			t.parts[j].loadColumn(&b.columns[x.slot], b.rows)
		}
		if t.fixed != nil {
			return p.probeFixedTuple(nil, 0, d.n)
		}
		for j, w := range d.selected {
			for mask := bits.Reverse64(w); mask != 0; mask &= mask - 1 {
				i := j*64 + bits.TrailingZeros64(mask)
				id, size := t.internBatch(i, d.n+p.added)
				p.hashCharge += t.hashUnits * costs.HashKey
				if id == d.n+p.added {
					// A lone decimal also uses tuple encoding, but needs
					// only the ordinary single-key representative.
					keys := d.pending[p.added : p.added+1]
					if len(k.roots) > 1 {
						keys = make([]Value, len(k.roots))
					}
					for j, x := range k.roots {
						keys[j] = b.columns[x.slot].value(i)
					}
					t.pending[p.added] = keys
					p.added++
					p.keyBytes += size
				}
				d.ids[i] = id
			}
		}
		return true
	}
	key := &b.columns[k.roots[0].slot]
	if p.text != nil {
		for j, w := range d.selected {
			for mask := bits.Reverse64(w); mask != 0; mask &= mask - 1 {
				i := j*64 + bits.TrailingZeros64(mask)
				group := p.internText(key.textAt(i), d.n)
				d.ids[i] = group.id - 1
				p.hashCharge += hashWork(int64(group.size)) * costs.HashKey
			}
		}
		return true
	}
	var words [typedBatchRows]uint64
	key.groupWords(b.rows, &words)
	return assignGroupOrdinals(p, key.nulls[:], 0, 8, words[:b.rows], func(i int, _ uint64) (Value, error) {
		return key.value(i), nil
	})
}
