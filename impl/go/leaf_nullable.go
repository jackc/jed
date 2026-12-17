package jed

import (
	"encoding/binary"
	"math"
	"math/bits"
)

// Convert page-relative NULL bits to run-relative presence bits. Clear
// the last word's unused bits so a bit walk stays within the run.
func (r *leafRun32) presentBitmap(nulls []byte, first int, match *[32]byte) int {
	return selectedBitmap(r.n, nulls, first, nil, 0, match)
}

// The shared predicate starts at the batch boundary. A column's run
// may start later if it follows a stored exception.
func selectedBitmap(rows int, nulls []byte, first int, selected *[32]byte, offset int, match *[32]byte) int {
	count := 0
	for j := 0; j < rows; j += 64 {
		window := uint64(math.MaxUint64) << (64 - min(64, rows-j))
		present := window &^ leafBitmapWord(nulls, first+j)
		if selected != nil {
			present &= leafBitmapWord(selected[:], offset+j)
		}
		count += bits.OnesCount64(present)
		binary.BigEndian.PutUint64(match[j/8:], present)
	}
	return count
}

// Keep the run at its physical length. The caller charges every row for
// a comparison, even when the interval covers every present value.
func (r *leafRun32) nullableCountSum(f rangeFold32, nulls []byte, first int) (int, int64) {
	var match [32]byte
	count := r.presentBitmap(nulls, first, &match)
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
