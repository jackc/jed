package jed

import (
	"encoding/binary"
	"math/bits"
	"slices"
)

// A packed lookup key is local to one scan with fixed column types.
// Each numeric component has a presence tag and a normalized word.
// A text length plus one distinguishes empty text from the zero NULL tag.
type tupleGroups struct {
	cols    []int
	parts   []tuplePart
	index   map[string]int
	scratch []byte
	pending [256][]Value
}

type tuplePart struct {
	text, floating bool
	words          [256]uint64
}

func newTupleGroups(cols []int, types []colType) *tupleGroups {
	t := &tupleGroups{cols: cols, parts: make([]tuplePart, len(cols)), index: make(map[string]int)}
	for j, c := range cols {
		t.parts[j].text = leafTextKey(&types[c])
		t.parts[j].floating = leafFloatType(&types[c])
	}
	return t
}

func (t *tupleGroups) slot(col int) int { return slices.Index(t.cols, col) }

func (t *tupleGroups) bind(l *paxLeaf) bool {
	for j, c := range t.cols {
		r := &l.regions[c]
		if t.parts[j].text {
			if !inlineTextRegion(r, l.dw) {
				return false
			}
		} else if !r.canFoldInteger() {
			return false
		}
	}
	return true
}

func (t *tupleGroups) word(x uint64) {
	t.scratch = binary.LittleEndian.AppendUint64(append(t.scratch, 1), x)
}

// A record callback may have created groups on an earlier leaf.
func (t *tupleGroups) seed(keys []Value, id int, regions []paxRegion) {
	t.scratch = t.scratch[:0]
	for j, k := range keys {
		switch k.kind {
		case ValNull:
			t.scratch = append(t.scratch, 0)
		case ValText:
			s := k.str()
			t.scratch = binary.AppendUvarint(t.scratch, uint64(len(s))+1)
			t.scratch = append(t.scratch, s...)
		default:
			t.word(packedGroupWord(k, regions[t.cols[j]].width))
		}
	}
	t.index[string(t.scratch)] = id
}

func (part *tuplePart) unpack(r *paxRegion, first, end int) {
	switch {
	case part.text:
		return
	case part.floating:
		r.floatWords(first, end-first, &part.words)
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
	return groupTextAt(r, row, dw)
}

func (t *tupleGroups) encode(l *paxLeaf, first, i int) int64 {
	t.scratch = t.scratch[:0]
	var size int64
	for j, c := range t.cols {
		part := &t.parts[j]
		if part.text {
			b := tupleText(&l.regions[c], first+i, l.dw)
			if b == nil {
				t.scratch = append(t.scratch, 0)
				continue
			}
			t.scratch = binary.AppendUvarint(t.scratch, uint64(len(b))+1)
			t.scratch = append(t.scratch, b...)
			size += int64(len(b))
		} else if l.isNull(c, first+i) {
			t.scratch = append(t.scratch, 0)
		} else {
			t.word(part.words[i])
		}
	}
	return size
}

// Materialize only first occurrences, preserving the original IEEE slots.
func (t *tupleGroups) representative(l *paxLeaf, first, i int, types []colType) ([]Value, bool) {
	keys := make([]Value, len(t.cols))
	for j, c := range t.cols {
		r := &l.regions[c]
		part := &t.parts[j]
		switch {
		case l.isNull(c, first+i):
			keys[j] = NullValue()
		case part.text:
			keys[j] = TextValue(string(tupleText(r, first+i, l.dw)))
		case part.floating:
			keys[j] = r.floatKey(first + i)
		default:
			v, err := forValue(&types[c], r.width, part.words[i])
			if err != nil {
				return nil, false
			}
			keys[j] = v
		}
	}
	return keys, true
}

func (p *groupFold) prepareTuple(l *paxLeaf, first, end int, groups []laneGroup, selected [4]uint64) bool {
	t := p.tuple
	if p.dense == nil {
		p.startDense(groups, l.regions)
	}
	p.dense.selected = selected
	for j, c := range t.cols {
		t.parts[j].unpack(&l.regions[c], first, end)
	}
	for j := 0; j < end-first; j += 64 {
		for active := bits.Reverse64(selected[j/64]); active != 0; active &= active - 1 {
			i := j + bits.TrailingZeros64(active)
			size := t.encode(l, first, i)
			p.hashCharge += size * costs.HashKey
			id, found := t.index[string(t.scratch)]
			if !found {
				keys, ok := t.representative(l, first, i, p.types)
				if !ok {
					return false
				}
				id = len(groups) + p.added
				t.index[string(t.scratch)] = id
				t.pending[p.added] = keys
				p.added++
				p.keyBytes += size
			}
			p.dense.ids[i] = id
		}
	}
	return true
}
