package jed

import (
	"math/bits"
	"sync/atomic"
	"unicode/utf8"
)

const (
	textUnchecked uint32 = iota + 1
	textInlineValid
	textNeedsRecords
)

// Check the entire region, including skipped rows. Compressed and
// external values need the record reader's scan-unit accounting. A
// malformed value also declines the fast path, without raising an error
// until the record reader actually touches it.
func inlineTextRegion(r *paxRegion, dw int) bool {
	if r.lazy != nil || r.width != 0 {
		return false
	}
	state := atomic.LoadUint32(&r.textState)
	switch state {
	case textInlineValid:
		return true
	case textNeedsRecords:
		return false
	}
	ok := checkInlineStrings(r, dw, true)
	if state == textUnchecked {
		// Concurrent first readers of the same page find the same answer.
		result := textNeedsRecords
		if ok {
			result = textInlineValid
		}
		atomic.StoreUint32(&r.textState, result)
	}
	return ok
}

func checkInlineStrings(r *paxRegion, dw int, text bool) bool {
	n := len(r.packed) / dw
	lo := uint32(0)
	for i := range n {
		hi := paxDirEnd(r.packed, i, dw)
		if lo != hi {
			payload, ok := inlineStringPayload(r.body[lo:hi])
			if !ok || text && !utf8.Valid(payload) {
				return false
			}
		}
		lo = hi
	}
	return true
}

// One test, rebound at each leaf. Cache only dictionary results, never
// page slices. Plain regions read the reached positions directly.
type leafBytes struct {
	atom   *spanAtom
	second *spanAtom  // adjacent ordered comparison on the same packed text column
	input  *typedExpr // native reader, otherwise a packed region
	dw     int
	dict   []byteTestResult
}

type byteTestResult struct {
	yes, no bool // neither for a comparison with NULL
	extra   int64
}

func (p *leafBytes) canPair(q *leafBytes) bool {
	return p != nil && q != nil && p.input == nil && q.input == nil &&
		p.second == nil && q.second == nil && p.atom.col == q.atom.col &&
		p.atom.kind == atomBytesOrder && q.atom.kind == atomBytesOrder
}

// Both comparisons use the same validated span and character count.
// The first base charge is unconditional and belongs to the predicate.
func (p *leafBytes) compareRange(payload []byte) (bool, int64) {
	a, b := p.atom, p.second
	width := cappedTextWidth(payload, max(a.kWidth, b.kWidth))
	extra := costs.VarlenCompare * int64(max(0, min(width, a.kWidth)-1))
	if !a.matchesText(payload) {
		return false, extra
	}
	extra += b.base + costs.VarlenCompare*int64(max(0, min(width, b.kWidth)-1))
	return b.matchesText(payload), extra
}

// A top-level prefix or pair of bounds starts with every row active.
// Stream the end offsets once and emit the final selection directly.
// Empty spans are NULL. Empty strings have a nonempty tagged representation.
func (p *leafBytes) selectPlain(r *paxRegion, first, rows int, match *[32]byte) (kept int, extra int64) {
	lo := uint32(0)
	if first > 0 {
		lo = paxDirEnd(r.packed, first-1, p.dw)
	}
	for i := range rows {
		hi := paxDirEnd(r.packed, first+i, p.dw)
		if lo == hi {
			continue
		}
		payload, _ := inlineStringPayload(r.body[lo:hi]) // validated by bind
		lo = hi
		var hit bool
		if p.second == nil {
			hit = p.atom.matchesText(payload) // LIKE has no length charge.
		} else {
			var charge int64
			hit, charge = p.compareRange(payload)
			extra += charge
		}
		if hit {
			match[i/8] |= 0x80 >> (i % 8)
			kept++
		}
	}
	return kept, extra
}

// The parser has checked directory extents and dictionary codes. Check
// even the positions that might be skipped by AND/OR: a compressed value
// or overflow reference needs the record callback's scan-unit accounting.
func (p *leafBytes) bind(r *paxRegion, dw int) bool {
	p.dw = dw
	if p.atom.text {
		if !inlineTextRegion(r, dw) {
			return false
		}
		if r.codes == nil {
			return true
		}
		// Rebuild the matches and costs for this predicate below.
	} else if r.lazy != nil || r.width != 0 {
		return false
	}
	n := len(r.packed) / dw
	if r.codes != nil {
		if cap(p.dict) < n {
			p.dict = make([]byteTestResult, n)
		}
		p.dict = p.dict[:n]
	}
	lo := uint32(0)
	for i := range n {
		hi := paxDirEnd(r.packed, i, dw)
		var payload []byte
		if lo != hi {
			var ok bool
			payload, ok = inlineStringPayload(r.body[lo:hi])
			if !ok {
				return false
			}
		}
		if r.codes != nil {
			p.dict[i] = p.compare(payload, lo == hi)
		}
		lo = hi
	}
	return true
}

func (p *leafBytes) compare(payload []byte, null bool) byteTestResult {
	a := p.atom
	if a.kind == atomNullTest {
		return byteTestResult{yes: null != a.negated, no: null == a.negated}
	}
	if null {
		return byteTestResult{}
	}
	if p.second != nil {
		hit, charge := p.compareRange(payload)
		return byteTestResult{yes: hit, no: !hit, extra: charge}
	}
	hit := a.matchesBytes(payload)
	return byteTestResult{yes: hit, no: !hit, extra: a.lengthCost(payload)}
}

func (p *leafBytes) at(r *paxRegion, i int) byteTestResult {
	lo := uint32(0)
	if i > 0 {
		lo = paxDirEnd(r.packed, i-1, p.dw)
	}
	hi := paxDirEnd(r.packed, i, p.dw)
	payload, _ := inlineStringPayload(r.body[lo:hi]) // validated by bind
	return p.compare(payload, lo == hi)
}

func (p *leafBytes) eval(b *predicateBatch, active *[4]uint64) leafTruth {
	var r *paxRegion
	var text *batchColumn
	var codes []byte
	if p.input != nil {
		c := p.input.eval(b.native, active)
		if c == nil {
			b.failed = true
			return leafTruth{}
		}
		text = c
	} else {
		r = &b.regions[p.atom.col]
		if r.codes != nil {
			codes = r.codes[b.first:]
		}
	}
	var result leafTruth
	for j, word := range active {
		for word != 0 {
			k := bits.LeadingZeros64(word)
			bit := uint64(1) << 63 >> k
			word &^= bit
			var v byteTestResult
			if codes != nil {
				v = p.dict[codes[64*j+k]]
			} else if text != nil {
				payload := text.textAt(64*j + k)
				v = p.compare(payload, payload == nil)
			} else {
				v = p.at(r, b.first+64*j+k)
			}
			b.charge += v.extra
			if b.perRow != nil {
				b.perRow[64*j+k] += v.extra
			}
			if v.yes {
				result.yes[j] |= bit
			} else if v.no {
				result.no[j] |= bit
			}
		}
	}
	return result
}
