package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// Keep the run at its physical length. The caller charges every row for
// a comparison, even when the interval covers every present value.
func (r *leafRun32) nullableCountSum(f rangeFold32, nulls []byte, first int) (int, int64) {
	var match [32]byte
	count := 0
	for j := 0; j < r.n; j += 64 {
		window := uint64(math.MaxUint64) << (64 - min(64, r.n-j))
		present := window &^ leafBitmapWord(nulls, first+j)
		count += bits.OnesCount64(present)
		binary.BigEndian.PutUint64(match[j/8:], present)
	}
	if count == 0 {
		return 0, 0
	}
	if f.span != math.MaxUint32 {
		switch {
		case r.width == 0:
			if r.base-f.start > f.span {
				return 0, 0
			}
		case (r.n-count)*8 <= r.n:
			// Few NULLs. Remove the result of testing just those slots
			// from the dense reduction, regardless of their stored bits.
			var n int
			var sum int64
			if r.width == 4 {
				n, sum = leafRange32(r.body, f)
			} else {
				n, sum = r.offsetCountSum(f)
			}
			if count != r.n {
				excluded := r.excluded(&match)
				missing, extra := r.scalarNullableRange(f, &excluded, 0)
				n, sum = n-missing, sum-extra
			}
			return n, sum
		case count*8 <= r.n:
			return r.scalarNullableRange(f, &match, 0)
		default:
			return leafNullableRange(r, f, &match)
		}
	}
	if !f.sum {
		return count, 0
	}
	return count, r.selectedSum(&match, count)
}

func (r *leafRun32) excluded(match *[32]byte) (excluded [32]byte) {
	for j := 0; j < r.n; j += 64 {
		window := uint64(math.MaxUint64) << (64 - min(64, r.n-j))
		b := binary.BigEndian.Uint64(match[j/8:])
		binary.BigEndian.PutUint64(excluded[j/8:], window&^b)
	}
	return excluded
}

// Visit only the indicated slots for sparse inputs, dense corrections
// and scalar tails. Choose the stored width once per bitmap word.
func (r *leafRun32) scalarNullableRange(f rangeFold32, match *[32]byte, first int) (count int, sum int64) {
	start := f.start - r.base
	add := func(x uint32) {
		keep := 0
		if x-start <= f.span {
			keep = 1
		}
		count += keep
		sum += int64(keep) * int64(x)
	}
	body := r.body
	for j := first &^ 63; j < r.n; j += 64 {
		b := binary.BigEndian.Uint64(match[j/8:])
		if j < first {
			b &= math.MaxUint64 >> (first - j)
		}
		switch r.width {
		case 1:
			n, total := selectedBytes(body[j:], b, start, f.span)
			count += n
			sum += total
		case 2:
			for ; b != 0; b &= b - 1 {
				i := j + 63 - bits.TrailingZeros64(b)
				add(uint32(binary.BigEndian.Uint16(body[2*i:])))
			}
		case 4:
			for ; b != 0; b &= b - 1 {
				i := j + 63 - bits.TrailingZeros64(b)
				add(binary.BigEndian.Uint32(body[4*i:]))
			}
		}
	}
	if !f.sum {
		return count, 0
	}
	return count, sum + int64(count)*(int64(r.base)-1<<31)
}

// Accumulate one bitmap word locally. Updating the outer totals inside
// this loop was slower on the one-byte mixed-NULL benchmark.
func selectedBytes(body []byte, b uint64, start, span uint32) (count int, total int64) {
	for ; b != 0; b &= b - 1 {
		x := uint32(body[63-bits.TrailingZeros64(b)])
		keep := 0
		if x-start <= span {
			keep = 1
		}
		count += keep
		total += int64(keep) * int64(x)
	}
	return count, total
}

// selectPresent keeps the run's base and width. Only its length and the
// slots passed to the integer kernel change. The scan still advances by
// the original row count, including NULLs.
func (r leafRun32) selectPresent(bitmap []byte, first int, dst *[256 * 4]byte) leafRun32 {
	end := first + r.n
	w := r.width
	src, out := 0, 0
	for row := first &^ 7; row < end; row += 8 {
		b := bitmap[row/8]
		if b == 0 {
			continue
		}
		// Ignore neighboring rows in the first and last bitmap bytes.
		var window byte = 0xff
		if row < first {
			window >>= first - row
		}
		if row+8 > end {
			window &= 0xff << (row + 8 - end)
		}
		b &= window
		if b == 0 {
			continue
		}
		nulls := bits.OnesCount8(b)
		r.n -= nulls
		if w == 0 {
			continue
		}
		// Copy long spans around isolated NULLs in one piece.
		if nulls == 1 {
			at := (row + bits.LeadingZeros8(b) - first) * w
			out += copy(dst[out:], r.body[src:at])
			src = at + w
			continue
		}
		// For denser NULLs visit just the present slots in this byte.
		// Reverse the MSB-first bits so clearing the low bit preserves order.
		start := max(0, row-first) * w
		if start > src {
			out += copy(dst[out:], r.body[src:start])
		}
		for present := bits.Reverse8(window &^ b); present != 0; present &= present - 1 {
			at := (row + bits.TrailingZeros8(present) - first) * w
			switch w {
			case 1:
				dst[out] = r.body[at]
			case 2:
				copy(dst[out:out+2], r.body[at:at+2])
			case 4:
				copy(dst[out:out+4], r.body[at:at+4])
			}
			out += w
		}
		src = (min(end, row+8) - first) * w
	}
	// Keep using the page directly when this run contained no NULLs.
	if src != 0 {
		out += copy(dst[out:], r.body[src:])
		r.body = dst[:out]
	}
	return r
}
