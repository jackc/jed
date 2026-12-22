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
	ok := checkInlineText(r, dw)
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

func checkInlineText(r *paxRegion, dw int) bool {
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

// One test, rebound at each leaf. Cache only dictionary results, never
// page slices. Plain regions read the reached positions directly.
type leafBytes struct {
	atom  *spanAtom
	input *typedExpr // native reader, otherwise a packed region
	dw    int
	dict  []byteTestResult
}

type byteTestResult struct {
	yes, no bool // neither for a comparison with NULL
	extra   int64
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
	n := len(r.ends) / dw
	if r.codes != nil {
		if cap(p.dict) < n {
			p.dict = make([]byteTestResult, n)
		}
		p.dict = p.dict[:n]
	}
	lo := uint32(0)
	for i := range n {
		hi := paxDirEnd(r.ends, i, dw)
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
	hit := a.matchesBytes(payload)
	return byteTestResult{yes: hit, no: !hit, extra: a.lengthCost(payload)}
}

func (p *leafBytes) at(r *paxRegion, i int) byteTestResult {
	lo := uint32(0)
	if i > 0 {
		lo = paxDirEnd(r.ends, i-1, p.dw)
	}
	hi := paxDirEnd(r.ends, i, p.dw)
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
