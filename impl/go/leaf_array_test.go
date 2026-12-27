package jed

import (
	"bytes"
	"testing"
)

// Compare with the bit-at-a-time definition, including partial words and
// offsets split across both byte and word boundaries.
func TestPackedArrayBits(t *testing.T) {
	for width := 0; width <= 64; width++ {
		var fields [37]uint64
		mask := ^uint64(0) >> (64 - width)
		want := make([]byte, (len(fields)*width+7)/8)
		got := make([]byte, len(want))
		writer := arrBitWriter{dst: got}
		for i := range fields {
			v := uint64(i) * 0x9e3779b97f4a7c15 & mask
			fields[i] = v
			writer.put(v, width)
			for j := range width {
				if v>>(width-1-j)&1 != 0 {
					bit := i*width + j
					want[bit/8] |= 0x80 >> (bit % 8)
				}
			}
		}
		writer.finish()
		if !bytes.Equal(got, want) {
			t.Fatalf("width %d: got %x, want %x", width, got, want)
		}
		for i, v := range fields {
			if x := getBits(got, i*width, width); x != v {
				t.Fatalf("width %d field %d: read %x, want %x", width, i, x, v)
			}
		}
	}
}

// Compaction must produce the canonical full encoder's bytes when
// deleting either extreme, shifting unaligned runs or losing all values.
func TestPackedArrayCompaction(t *testing.T) {
	for _, scalar := range []scalarType{scalarInt16, scalarInt32, scalarInt64} {
		ty := colType{Elem: &colType{Scalar: scalar}}
		w := arrElemWidth(ty)
		span := func(values ...uint64) []byte {
			b := make([]byte, 11+len(values)*w)
			b[1], b[6], b[10] = 1, byte(len(values)), 1
			for i, v := range values {
				putBEUint(b[11+i*w:11+(i+1)*w], v)
			}
			return b
		}
		for width := 0; width <= 8*w; width++ {
			high := ^uint64(0) >> (64 - 8*w)
			offset := ^uint64(0) >> (64 - width)
			base := high - offset
			values := make([]uint64, 254)
			for i := range values {
				values[i] = base + min(1, offset) + (uint64(i) & (offset >> 2))
			}
			empty := []byte{0, 0, 0}
			vb := [][]byte{
				span(base), span(high), span(values[0]), nil, empty,
				span(values...), span(values[0], values[1]), nil, empty,
				nil, empty, nil, empty, nil, empty, nil, empty, span(values[:7]...),
			}
			source := encodeRegion(ty, len(vb), vb, nil)
			if source[0] != regionArr || int(source[1+len(vb)+w]) != width {
				t.Fatalf("%d-byte elements: expected width %d", w, width)
			}
			r := lazyRegion{kind: regionArr, ty: ty, n: len(vb), dw: 2, raw: source[1:]}
			if err := r.buildArrIndex(); err != nil {
				t.Fatal(err)
			}
			for _, slots := range [][]int32{
				{0, 1, 3, 4, 5, 7, 8, 17},
				{1, 2, 5, 6, 17},
				{0, 2, 5, 17},
				{2, 5, 6, 17},
				{2},
				{3, 4, 7, 8, 9, 10},
			} {
				survivors := make([][]byte, len(slots))
				for i, at := range slots {
					survivors[i] = vb[at]
				}
				want := encodeRegion(ty, len(slots), survivors, nil)
				if got := r.compactArrays(slots, nil); !bytes.Equal(got, want) {
					t.Fatalf("%d-byte elements, width %d, slots %v: compacted bytes differ", w, width, slots)
				}
			}
			// A single NULL loses to plain. A missing private record
			// cannot be ignored even if the first two slots prove the range.
			if r.compactArrays([]int32{3}, nil) != nil || r.compactArrays([]int32{0, 1, -1}, nil) != nil {
				t.Fatal("expected general encoder fallback")
			}
		}
	}
}

// A private minimum can invalidate an earlier high-bit witness. Original
// offsets 0 and 8 prove a four-bit range, but from 99 the last value 115
// needs five bits. Also cross a sparse count block and end on its boundary.
func TestPackedArrayMixedEdits(t *testing.T) {
	ty := colType{Elem: &colType{Scalar: scalarInt16}}
	span := func(words ...uint64) []byte {
		b := make([]byte, 11+len(words)*2)
		b[1], b[6], b[10] = 1, byte(len(words)), 1
		for i, v := range words {
			putBEUint(b[11+i*2:13+i*2], v)
		}
		return b
	}
	empty := []byte{0, 0, 0}
	vb := make([][]byte, 2*arrIndexRows)
	vb[0], vb[1], vb[2] = span(100, 108), span(103), empty
	vb[15], vb[16], vb[17], vb[31] = span(107), span(104), span(110, 102), span(115)
	source := encodeRegion(ty, len(vb), vb, nil)
	r := lazyRegion{kind: regionArr, ty: ty, n: len(vb), dw: 2, raw: source[1:]}
	if err := r.buildArrIndex(); err != nil {
		t.Fatal(err)
	}
	private := [][]byte{span(99), nil, empty, span(103, 101), span(65535), span(106)}
	for _, slots := range [][]int32{
		{0, -1, 2, 15, 16, 17, 31},
		{0, -2, 3, -3, 15, -4, 17, 31},
		{0, -5, 1, 2, 3, 16, 31},
		{-6, 1, 3, 15, 16, -2},
		{-4, -1, -2, -5},
		{-3, 2, 3, -2},
		{1, -2, 3},
	} {
		values := make([][]byte, len(slots))
		for i, at := range slots {
			if at < 0 {
				values[i] = private[^at]
			} else {
				values[i] = vb[at]
			}
		}
		want := encodeRegion(ty, len(slots), values, nil)
		got := r.compactArrays(slots, func(i int) ([]byte, error) { return values[i], nil })
		if !bytes.Equal(got, want) {
			t.Fatalf("slots %v: got %x, want %x", slots, got, want)
		}
	}
	for _, invalid := range [][]byte{
		{1}, {0, 1}, {0, 1, 1, 0, 0, 0, 1, 0, 0, 0, 1, 0, 3}, span(make([]uint64, 255)...),
	} {
		if got := r.compactArrays([]int32{0, -1, 31}, func(int) ([]byte, error) { return invalid, nil }); got != nil {
			t.Fatal("accepted an ineligible private span")
		}
	}
	if got := r.compactArrays([]int32{0, -1, 0}, func(int) ([]byte, error) { return nil, nil }); got != nil {
		t.Fatal("accepted repeated original slot")
	}
	putBEUint(r.raw[r.n:r.n+2], 65535)
	if r.compactArrays([]int32{0, 31}, nil) != nil {
		t.Fatal("accepted a wrapped source offset")
	}
	r.raw = r.raw[:len(r.raw)-1]
	if r.buildArrIndex() == nil {
		t.Fatal("accepted truncated offset stream")
	}

	// A constant source gains a one-bit offset. The private bodies total
	// more than a page even though the resulting stream fits comfortably.
	constant := span(0)
	source = encodeRegion(ty, 1, [][]byte{constant}, nil)
	r = lazyRegion{kind: regionArr, ty: ty, n: 1, dw: 2, raw: source[1:]}
	if err := r.buildArrIndex(); err != nil {
		t.Fatal(err)
	}
	words := make([]uint64, 254)
	words[0] = 1
	big := span(words...)
	slots := make([]int32, 2+maxPageSize/(2*len(words)))
	values := make([][]byte, len(slots))
	values[0] = constant
	for i := 1; i < len(slots); i++ {
		slots[i], values[i] = -int32(i), big
	}
	get := func(i int) ([]byte, error) { return values[i], nil }
	if !bytes.Equal(r.compactArrays(slots, get), encodeRegion(ty, len(slots), values, nil)) {
		t.Fatal("dense private edits differ from full encoding")
	}
	putBEUint(big[11:13], 65535)
	if r.compactArrays(slots, get) != nil {
		t.Fatal("accepted a widened stream larger than a page")
	}
}
