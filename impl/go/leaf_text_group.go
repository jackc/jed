package jed

import (
	"math/bits"
	"unicode/utf8"
)

// Only scalar text has both the text carrier and exact byte equality.
// In particular, blank-padded character keys have different equality.
func leafTextKey(t *colType) bool {
	return !t.Composite && t.Elem == nil && t.RangeElem == nil && t.Enum == nil &&
		t.Host == nil && t.Scalar.IsText() && t.Scalar.isClass(layoutVarbytes) && t.Scalar.usesClassEquality()
}

func textKeySize(v Value) int64 {
	if v.kind == ValText {
		return int64(len(v.str()))
	}
	return 0
}

// The text index, like the numeric direct index, may contain provisional
// groups during preflight. A decline discards it and materializes only the
// committed prefix. Codes belong to one leaf and cannot identify groups
// across leaves.
type textGroups struct {
	index map[string]int
	dict  []textOrdinal
	dw    int
}

type textOrdinal struct {
	id   int // ordinal + 1, zero means unseen
	size int
}

// Every row owes storage units, even one rejected by WHERE. Leave
// compressed or external keys to the record callback.
func inlineTextRegion(r *paxRegion, dw int) bool {
	if r.lazy != nil || r.width != 0 {
		return false
	}

	n := len(r.ends) / dw
	lo := uint32(0)
	for i := range n {
		hi := paxDirEnd(r.ends, i, dw)
		if lo != hi {
			payload, ok := inlineStringPayload(r.body[lo:hi])
			if !ok || !utf8.Valid(payload) {
				return false
			}
		}
		lo = hi
	}
	return true
}

func (t *textGroups) bind(r *paxRegion, dw int) bool {
	if !inlineTextRegion(r, dw) {
		return false
	}
	t.dw = dw
	if r.codes != nil {
		n := len(r.ends) / dw
		if cap(t.dict) < n {
			t.dict = make([]textOrdinal, n)
		}
		t.dict = t.dict[:n]
		clear(t.dict)
	}
	return true
}

// Visit survivors in input order, using a dictionary code only as a
// shortcut to an exact lookup. The first selected row fixes the ordinal.
func (p *groupFold) prepareText(l *paxLeaf, first, end int, groups []laneGroup, selected [4]uint64) {
	t := p.text
	if p.dense == nil {
		t.index = make(map[string]int, len(groups))
		p.startDense(groups, l.regions)
	}
	d := p.dense
	d.selected = selected
	r := &l.regions[p.key]
	for j := 0; j < end-first; j += 64 {
		for active := bits.Reverse64(selected[j/64]); active != 0; active &= active - 1 {
			i := j + bits.TrailingZeros64(active)
			row := first + i
			var group textOrdinal
			if r.codes != nil {
				code := r.codes[row]
				group = t.dict[code]
				if group.id == 0 {
					group = p.internText(groupTextAt(r, int(code), t.dw), len(groups))
					t.dict[code] = group
				}
			} else {
				group = p.internText(groupTextAt(r, row, t.dw), len(groups))
			}
			d.ids[i] = group.id - 1
			p.hashCharge += int64(group.size) * costs.HashKey
		}
	}
}

// The region was checked at bind. A zero-length span is NULL.
// Empty text has an inline tag and a non-nil, zero-length payload.
func groupTextAt(r *paxRegion, i, dw int) []byte {
	lo := uint32(0)
	if i > 0 {
		lo = paxDirEnd(r.ends, i-1, dw)
	}
	hi := paxDirEnd(r.ends, i, dw)
	if lo == hi {
		return nil
	}
	payload, _ := inlineStringPayload(r.body[lo:hi])
	return payload
}

func (p *groupFold) internText(payload []byte, base int) textOrdinal {
	t, d := p.text, p.dense
	if payload == nil {
		if d.null < 0 {
			d.null = base + p.added
			d.pending[p.added] = NullValue()
			p.added++
		}
		return textOrdinal{id: d.null + 1}
	}

	id, ok := t.index[string(payload)]
	if !ok {
		key := string(payload)
		id = base + p.added
		t.index[key] = id
		d.pending[p.added] = TextValue(key)
		p.added++
		p.keyBytes += int64(len(key))
	}
	return textOrdinal{id: id + 1, size: len(payload)}
}
