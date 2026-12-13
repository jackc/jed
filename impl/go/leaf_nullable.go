package jed

import "math/bits"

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
