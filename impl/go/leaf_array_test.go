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
			r.buildArrIndex()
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
				if got := r.compactArrays(slots); !bytes.Equal(got, want) {
					t.Fatalf("%d-byte elements, width %d, slots %v: compacted bytes differ", w, width, slots)
				}
			}
			// A single NULL loses to plain. A private record needs the
			// general encoder even if the first two slots prove the range.
			if r.compactArrays([]int32{3}) != nil || r.compactArrays([]int32{0, 1, -1}) != nil {
				t.Fatal("expected general encoder fallback")
			}
		}
	}
}
