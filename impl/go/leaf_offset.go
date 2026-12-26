package jed

import (
	"encoding/binary"
	"math"
)

// A leafRun32 holds up to 256 slots from a page or bitmap selection. Width 4 holds
// plain sign-flipped words, 1 and 2 hold offsets, and 0 repeats the base.
type leafRun32 struct {
	body     []byte
	base     uint32
	width, n int
}

// An int16 slot is a two-byte offset from MinInt16. Translate the
// base once, so every int32 kernel sees the same sign-flipped domain.
func (r *paxRegion) bias32() uint32 {
	if r.width == 2 {
		return 1<<31 - 1<<15
	}
	return 0
}

func (r *paxRegion) canFold32() bool {
	return r.width <= 4 && r.canFoldInteger()
}

func (r *paxRegion) canFoldInteger() bool {
	if r.width != 2 && r.width != 4 && r.width != 8 {
		return false
	}
	if !r.isFOR {
		return r.body != nil
	}
	// Parsing checks the extent but doesn't decode each offset. Keep the
	// ordinary reader if adding the widest possible offset could wrap.
	maxOffset := uint64(1)<<(8*r.forBW) - 1
	top := uint64(1)<<(8*r.width) - 1
	return r.forBase <= top-maxOffset
}

func (r *paxRegion) exception32(k int) uint32 {
	if r.width == 2 {
		return uint32(binary.BigEndian.Uint16(r.exc.bodies[2*k:]))
	}
	return binary.BigEndian.Uint32(r.exc.bodies[4*k:])
}

// offsetRun32 stops before the next exception. At the exception itself, consume
// its stored word as a constant run and never fold the placeholder offset.
func (r *paxRegion) offsetRun32(first, end int) leafRun32 {
	for k := 0; r.exc != nil && k < len(r.exc.rows)/2; k++ {
		at := int(binary.BigEndian.Uint16(r.exc.rows[2*k:]))
		if at == first {
			return leafRun32{base: r.bias32() + r.exception32(k), n: 1}
		}
		if at > first {
			end = min(end, at)
			break
		}
	}
	w := int(r.forBW)
	return leafRun32{body: r.packed[first*w : end*w], base: r.bias32() + uint32(r.forBase), width: w, n: end - first}
}

func (r *leafRun32) offsetMinMax() (uint32, uint32) {
	if r.width == 0 {
		return r.base, r.base
	}
	lo, hi := leafOffsetMinMax(r.body, r.width)
	return r.base + lo, r.base + hi
}

func (r *leafRun32) offsetCountSum(f rangeFold32) (int, int64) {
	// (base + offset) - start == offset - (start - base), including
	// wrapping intervals. A sum of 256 uint16 offsets fits in 24 bits.
	f.start -= r.base
	count, total := r.n, uint32(0)
	if r.width == 0 {
		if -f.start > f.span {
			return 0, 0
		}
	} else if f.sum || f.span != math.MaxUint32 {
		count, total = leafOffsetRange(r.body, r.width, f)
	}
	if !f.sum {
		return count, 0
	}
	return count, int64(total) + int64(count)*(int64(r.base)-1<<31)
}

func scalarOffsetMinMax(body []byte, width int) (uint32, uint32) {
	lo, hi := uint32(math.MaxUint32), uint32(0)
	if width == 1 {
		for _, x := range body {
			lo, hi = min(lo, uint32(x)), max(hi, uint32(x))
		}
	} else {
		for len(body) >= 2 {
			x := uint32(binary.BigEndian.Uint16(body))
			lo, hi = min(lo, x), max(hi, x)
			body = body[2:]
		}
	}
	return lo, hi
}

func scalarOffsetRange(body []byte, width int, f rangeFold32) (count int, total uint32) {
	if f.span == math.MaxUint32 {
		if width == 1 {
			for _, x := range body {
				total += uint32(x)
			}
			return len(body), total
		}
		count = len(body) / 2
		for len(body) >= 2 {
			total += uint32(binary.BigEndian.Uint16(body))
			body = body[2:]
		}
		return count, total
	}
	for len(body) > 0 {
		x := uint32(body[0])
		if width == 2 {
			x = uint32(binary.BigEndian.Uint16(body))
		}
		match := uint32(0)
		if x-f.start <= f.span {
			match = 1
		}
		count += int(match)
		total += match * x
		body = body[width:]
	}
	return count, total
}
