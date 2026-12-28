package jed

import (
	"bytes"
	"hash/maphash"
	"math/bits"
)

// Only scalar text has both the text carrier and exact byte equality.
// In particular, blank-padded character keys have different equality.
func leafTextKey(t *colType) bool {
	return !t.Composite && t.Elem == nil && t.RangeElem == nil && t.Enum == nil &&
		t.Host == nil && t.Scalar.IsText() && t.Scalar.isClass(layoutVarbytes) && t.Scalar.usesClassEquality()
}

// A registered byte carrier can use the same span index as text when
// equality compares complete bodies. Its bytes need no UTF-8 validation.
func leafBinaryKey(t *colType) bool {
	return !t.Composite && t.Elem == nil && t.RangeElem == nil && t.Enum == nil &&
		retainedBinary(t) && t.Host.kind == hostKindClass && t.Host.stringInput == nil
}

func leafSpanKey(t *colType) bool { return leafTextKey(t) || leafBinaryKey(t) }

// A type modifier can change the stored width. Use that width to read
// the leaf, but use the registered class for logical sizing, as memValueBytes does.
func (l *paxLeaf) groupSpans(c int, binary *colType) bool {
	r := &l.regions[c]
	if binary == nil {
		return inlineTextRegion(r, l.dw)
	}
	if width, fixed := binary.hostBytesWidth(); fixed {
		// The slot reader borrows directly from body. Elided keys and
		// encoded words need the ordinary decoder to reconstruct it.
		return width > 0 && r.width == width && !r.elided && !r.isFOR && !r.isBits &&
			r.lazy == nil && r.codes == nil && len(r.bitmap) == (l.n+7)/8 && len(r.body) == l.n*width
	}
	return r.lazy == nil && r.width == 0 && checkInlineStrings(r, l.dw, false)
}

func groupSpanSize(n int, binary *colType) int {
	if binary != nil && binary.Host.class() == layoutBytes {
		return 0
	}
	return n
}

// The span index, like the numeric direct index, may contain provisional
// groups during preflight. A decline discards it and materializes only the
// committed prefix. Codes belong to one leaf and cannot identify groups
// across leaves.
type textGroups struct {
	binary *colType // nil for UTF-8 text
	seed   maphash.Seed
	index  []textBucket
	blocks []*[typedBatchRows][]byte
	buffer textBuffer
	dict   []textOrdinal
}

type textOrdinal struct {
	id   int // ordinal + 1, zero means unseen
	size int
}

func (t *textGroups) bind(l *paxLeaf, c int) bool {
	if !l.groupSpans(c, t.binary) {
		return false
	}
	r := &l.regions[c]
	if r.codes != nil {
		n := len(r.packed) / l.dw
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
					group = p.internText(groupSpanAt(r, int(code), l.dw), d.n)
					t.dict[code] = group
				}
			} else {
				group = p.internText(groupSpanAt(r, row, l.dw), d.n)
			}
			d.ids[i] = group.id - 1
			p.hashCharge += hashWork(int64(group.size)) * costs.HashKey
		}
	}
}

// Only a nil span is NULL. Empty bodies have a tag and yield a non-nil
// zero-length payload. The region was checked at bind.
func groupSpanAt(r *paxRegion, i, dw int) []byte {
	if w := r.width; w != 0 {
		if r.bitmap[i/8]&(0x80>>(i%8)) != 0 {
			return nil
		}
		return r.body[i*w : (i+1)*w]
	}
	lo := uint32(0)
	if i > 0 {
		lo = paxDirEnd(r.packed, i-1, dw)
	}
	hi := paxDirEnd(r.packed, i, dw)
	if lo == hi {
		return nil
	}
	payload, _ := inlineStringPayload(r.body[lo:hi])
	return payload
}

// A fold uses one representation throughout. For ordinary text retain
// its hash so growth never rereads large payloads. For an injective
// integer cast retain the exact input instead, hashing only for placement.
type textBucket struct {
	word uint64
	id   int // ordinal + 1, zero means vacant
}

func (t *textGroups) at(i int) []byte {
	return t.blocks[i/typedBatchRows][i%typedBatchRows]
}

func (t *textGroups) grow(integer bool) {
	index := make([]textBucket, max(16, 2*len(t.index)))
	for _, b := range t.index {
		if b.id == 0 {
			continue
		}
		mask := uint64(len(index) - 1)
		hash := b.word
		if integer {
			hash = maphash.Comparable(t.seed, b.word)
		}
		i := hash & mask
		for index[i].id != 0 {
			i = (i + 1) & mask
		}
		index[i] = b
	}
	t.index = index
}

// The caller owns the next ordinal. A hit leaves it available, including
// when several equal keys occur in the same speculative window.
func (t *textGroups) probe(payload []byte, hash uint64, next int) int {
	if next >= len(t.index)*3/4 {
		t.grow(false)
	}
	mask := uint64(len(t.index) - 1)
	i := hash & mask
	for t.index[i].id != 0 {
		b := t.index[i]
		if b.word == hash && bytes.Equal(t.at(b.id-1), payload) {
			return b.id - 1
		}
		i = (i + 1) & mask
	}
	t.index[i] = textBucket{word: hash, id: next + 1}
	return next
}

func (t *textGroups) intern(payload []byte, hash uint64, next int) int {
	if id := t.probe(payload, hash, next); id != next {
		return id
	}
	t.buffer.reserve(len(payload))
	key := t.buffer.take(len(payload))
	copy(key, payload)
	t.appendKey(next, key)
	return next
}

// Compare the exact word before formatting. The caller appends the
// rendered key only when this returns the next unused ordinal.
func (t *textGroups) integerOrdinal(word uint64, next int) int {
	if next >= len(t.index)*3/4 {
		t.grow(true)
	}
	mask := uint64(len(t.index) - 1)
	i := maphash.Comparable(t.seed, word) & mask
	for t.index[i].id != 0 {
		if t.index[i].word == word {
			return t.index[i].id - 1
		}
		i = (i + 1) & mask
	}
	t.index[i] = textBucket{word: word, id: next + 1}
	return next
}

func (t *textGroups) appendKey(id int, key []byte) {
	if id%typedBatchRows == 0 {
		t.blocks = append(t.blocks, new([typedBatchRows][]byte))
	}
	t.blocks[id/typedBatchRows][id%typedBatchRows] = key
}

func (p *groupFold) internText(payload []byte, base int) textOrdinal {
	t, d := p.text, p.dense
	next := base + p.added
	if payload == nil {
		if d.null < 0 {
			d.null = next
			t.appendKey(next, nil)
			p.added++
		}
		return textOrdinal{id: d.null + 1}
	}
	id := t.intern(payload, maphash.Bytes(t.seed, payload), next)
	size := groupSpanSize(len(payload), t.binary)
	if id == next {
		p.added++
		p.keyBytes += int64(size)
	}
	return textOrdinal{id: id + 1, size: size}
}

func newTextGroups() *textGroups {
	return &textGroups{seed: maphash.MakeSeed()}
}

// Import a scalar prefix without changing its representatives or charges.
func (t *textGroups) seedKey(i int, s string) {
	t.intern([]byte(s), maphash.String(t.seed, s), i)
}

func (p *groupFold) entryPayload(id int, g *laneGroup) int64 {
	if p.text != nil {
		return int64(groupSpanSize(len(p.text.at(id)), p.text.binary))
	}
	return g.payload()
}
