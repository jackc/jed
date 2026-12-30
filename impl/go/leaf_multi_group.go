package jed

import (
	"encoding/binary"
	"math/bits"
	"slices"
)

// A packed lookup key is local to one scan with fixed column types.
// Each numeric component has a presence tag and a normalized word.
// A text length plus one distinguishes empty text from the zero NULL tag.
type tupleKey struct {
	hashUnits int64 // priced payload of the last encoded key
	parts     []tuplePart
	scratch   []byte
}

type tupleGroups struct {
	tupleKey
	cols    []int
	expr    *leafExpressions
	index   map[string]int
	fixed   *fixedGroupIndex
	short   *shortTextIndex
	pending [256][]Value
}

type tuplePart struct {
	column         *batchColumn // typed input, bound for one block
	binary         *colType     // a byte span with its own SQL carrier
	span, floating bool
	words          [256]uint64
}

func newTupleGroups(cols []int, types []colType) *tupleGroups {
	t := &tupleGroups{cols: cols}
	t.parts = make([]tuplePart, len(cols))
	var classes [3]layoutClass
	fixed := len(cols) <= len(classes)
	for j, c := range cols {
		if c >= len(types) {
			fixed = false // scalar expression evaluated one record at a time
			continue
		}
		if fixed {
			if layout, ok := types[c].Scalar.layout(); ok {
				classes[j] = layout.class
			} else {
				fixed = false
			}
		}
		t.parts[j].span = leafSpanKey(&types[c])
		if t.parts[j].span && types[c].Host != nil {
			t.parts[j].binary = &types[c]
		}
		t.parts[j].floating = leafFloatType(&types[c])
	}
	if fixed {
		t.fixed = newFixedGroupIndex(classes[:len(cols)])
	}
	if t.fixed == nil {
		t.index = make(map[string]int)
	}
	return t
}

func (t *tupleGroups) slot(col int) int { return slices.Index(t.cols, col) }

func (part *tuplePart) bind(l *paxLeaf, c int) bool {
	r := &l.regions[c]
	if part.span {
		return l.groupSpans(c, part.binary)
	}
	return r.canFoldInteger() || r.boolRegion()
}

func (t *tupleGroups) bind(l *paxLeaf) bool {
	for j, c := range t.cols {
		if c < len(l.regions) && !t.parts[j].bind(l, c) {
			return false
		}
	}
	return t.expr == nil || t.expr.bind(l)
}

func (t *tupleKey) word(x uint64) {
	t.scratch = binary.LittleEndian.AppendUint64(append(t.scratch, 1), x)
}

func (t *tupleKey) text(b []byte) int64 {
	if b == nil {
		t.scratch = append(t.scratch, 0)
		return 0
	}
	t.scratch = binary.AppendUvarint(t.scratch, uint64(len(b))+1)
	t.scratch = append(t.scratch, b...)
	return int64(len(b))
}

// Computed positions have no physical width. Compare their full lane
// words, normalizing both zero signs and every NaN just as for stored floats.
func (t *tupleGroups) appendValue(k Value, width int) int64 {
	switch {
	case k.IsNull():
		t.scratch = append(t.scratch, 0)
	case laneSpanValue(k):
		s := k.str()
		t.scratch = binary.AppendUvarint(t.scratch, uint64(len(s))+1)
		t.scratch = append(t.scratch, s...)
		return memPayloadBytes(k)
	default:
		if width == 0 {
			t.word(uint64(laneGroupKey(k)))
		} else {
			t.word(packedGroupWord(k, width))
		}
	}
	return 0
}

// Typed windows and the record visitor normalize the same words.
// A packed index uses the source widths for its integer sign bias.
func (f *fixedGroupIndex) internValues(keys []Value, id int, regions []paxRegion, cols []int) int {
	var key fixedGroupKey
	for j, v := range keys {
		if v.IsNull() {
			key[3] |= 1 << j
			continue
		}
		width := 8
		if regions != nil {
			width = regions[cols[j]].width
		}
		key[j] = packedGroupWord(v, width)
	}
	return f.intern(key, id)
}

// A record callback may have created groups on an earlier leaf.
func (t *tupleGroups) seed(keys []Value, id int, regions []paxRegion, typed bool) {
	// Keep probes in the same index as an existing record prefix.
	t.short = nil
	if t.fixed != nil {
		if typed {
			regions = nil
		}
		t.fixed.internValues(keys, id, regions, t.cols)
		return
	}
	t.scratch = t.scratch[:0]
	for j, k := range keys {
		width := 0
		if typed {
			width = 8
		} else if c := t.cols[j]; c < len(regions) {
			width = regions[c].width
		}
		t.appendValue(k, width)
	}
	t.index[string(t.scratch)] = id
}

func (part *tuplePart) unpack(r *paxRegion, first, end int) {
	switch {
	case part.span:
		return
	case part.floating:
		r.floatWords(first, end-first, &part.words)
	case r.width == 1:
		r.boolWords(first, part.words[:end-first])
	case r.width == 2:
		var raw [256]uint16
		r.unpack16(first, end, &raw)
		for i, x := range raw[:end-first] {
			part.words[i] = uint64(x)
		}
	case r.width == 4:
		var raw [256]uint32
		r.unpack32(first, end, &raw)
		for i, x := range raw[:end-first] {
			part.words[i] = uint64(x)
		}
	default:
		r.unpack64(first, end, &part.words)
	}
}

func tupleText(r *paxRegion, row, dw int) []byte {
	if r.codes != nil {
		row = int(r.codes[row])
	}
	return groupSpanAt(r, row, dw)
}

func (t *tupleGroups) encode(l *paxLeaf, first, i int) int64 {
	t.scratch = t.scratch[:0]
	var size int64
	t.hashUnits = 0
	for j, c := range t.cols {
		if c >= len(l.regions) {
			n := t.appendValue(t.expr.row[c], 0)
			size += n
			t.hashUnits += hashWork(n)
			continue
		}
		part := &t.parts[j]
		if part.span {
			body := tupleText(&l.regions[c], first+i, l.dw)
			t.text(body)
			n := int64(groupSpanSize(len(body), part.binary))
			size += n
			t.hashUnits += hashWork(n)
		} else if l.isNull(c, first+i) {
			t.scratch = append(t.scratch, 0)
		} else {
			t.word(part.words[i])
		}
	}
	return size
}

func (part *tuplePart) value(l *paxLeaf, c, first, i int, types []colType) (Value, bool) {
	r := &l.regions[c]
	switch {
	case l.isNull(c, first+i):
		return NullValue(), true
	case part.binary != nil:
		return hostValueOf(part.binary.Host, string(tupleText(r, first+i, l.dw))), true
	case part.span:
		return TextValue(string(tupleText(r, first+i, l.dw))), true
	case part.floating:
		return r.floatKey(first + i), true
	case r.width == 1:
		return BoolValue(part.words[i] != 0), true
	default:
		v, err := forValue(&types[c], r.width, part.words[i])
		return v, err == nil
	}
}

// Materialize only first occurrences, preserving the original IEEE slots.
func (t *tupleGroups) representative(l *paxLeaf, first, i int, types []colType, keys []Value) bool {
	for j, c := range t.cols {
		if c >= len(types) {
			keys[j] = t.expr.row[c]
			continue
		}
		v, ok := t.parts[j].value(l, c, first, i, types)
		if !ok {
			return false
		}
		keys[j] = v
	}
	return true
}

func (p *groupFold) prepareTuple(l *paxLeaf, first, end int, groups []laneGroup, selected [4]uint64, m *costMeter) bool {
	t := p.tuple
	// Operand scratch columns and computed keys have independent slot spaces.
	types := p.types[:len(l.regions)]
	if p.dense == nil {
		p.startDense(groups, l.regions)
	}
	p.dense.selected = selected
	for j, c := range t.cols {
		if c < len(l.regions) {
			t.parts[j].unpack(&l.regions[c], first, end)
		}
	}
	if t.fixed != nil {
		return p.probeFixedTuple(l, first, p.dense.n)
	}
	if t.expr != nil && !t.expr.begin(l, first, end, m) {
		return false
	}
	for j := 0; j < end-first; j += 64 {
		for active := bits.Reverse64(selected[j/64]); active != 0; active &= active - 1 {
			i := j + bits.TrailingZeros64(active)
			if t.expr != nil && !t.expr.evaluate(l, first, i, types) {
				return false
			}
			size := t.encode(l, first, i)
			p.hashCharge += t.hashUnits * costs.HashKey
			id, found := t.index[string(t.scratch)]
			if !found {
				keys := make([]Value, len(t.cols))
				if !t.representative(l, first, i, types, keys) {
					return false
				}
				id = p.dense.n + p.added
				t.index[string(t.scratch)] = id
				t.pending[p.added] = keys
				p.added++
				p.keyBytes += size
			}
			p.dense.ids[i] = id
		}
	}
	if t.expr != nil {
		p.charge += t.expr.probe.Accrued
	}
	return true
}
