package jed

import (
	"math/bits"
	"simd"
)

// Limit the SIMD index and the largest rebuild. Overflow entries remain
// subject to the same group reservations and spill rules as bucket entries.
const maxGroupHashSlots = 1 << 16

// Each bucket holds one vector of full key words and a parallel slice of
// group ordinals. Occupied lanes are a prefix, so even the zero word
// (the minimum integer) can be distinguished from an unused lane.
type groupHash struct {
	base     uint64
	prefix   int // consecutive keys whose ordinal is word - base
	words16  []uint16
	words32  []uint32
	words64  []uint64
	ids      []int
	used     []int
	shift    uint
	overflow map[uint64]int
}

// The first collision can occur in the middle of a batch. Rebuild from
// committed groups and provisional keys in the same ordinal order, so
// earlier rows in that batch keep their IDs. NULL has its own ordinal.
func newGroupHash(d *denseGroups, pending []Value, width int) *groupHash {
	h := &groupHash{}
	if d.hash != nil {
		h.base, h.prefix = d.hash.base, d.hash.prefix
	} else if d.n+len(pending) == denseKeySlots && d.null < 0 {
		// A full direct index may be a run of adjacent keys. Validate
		// both the complete word and the first-seen ordinal in every slot.
		h.base = packedGroupWord(d.keyAt(0), width)
		for h.prefix < denseKeySlots {
			word := h.base + uint64(h.prefix)
			slot := d.slots[word&(denseKeySlots-1)]
			if slot.word != word || int(slot.id) != h.prefix+1 {
				break
			}
			h.prefix++
		}
	}
	lanes, wordBits := (simd.Uint64s{}).Len(), 64
	if width == 2 {
		lanes, wordBits = (simd.Uint16s{}).Len(), 32 // high bits of the same product as int32
	} else if width == 4 {
		lanes, wordBits = (simd.Uint32s{}).Len(), 32
	}
	buckets := 64
	for buckets*lanes < maxGroupHashSlots && buckets*lanes*3/4 < d.n-h.prefix+typedBatchRows {
		buckets *= 2
	}
	h.ids = make([]int, buckets*lanes)
	h.used = make([]int, buckets)
	h.shift = uint(wordBits - bits.TrailingZeros(uint(buckets)))
	if width == 2 {
		h.words16 = make([]uint16, len(h.ids))
	} else if width == 4 {
		h.words32 = make([]uint32, len(h.ids))
	} else {
		h.words64 = make([]uint64, len(h.ids))
	}
	for i := h.prefix; i < d.n; i++ {
		key := d.keyAt(i)
		if !key.IsNull() {
			h.intern(packedGroupWord(key, width), i)
		}
	}
	for i, key := range pending {
		if !key.IsNull() {
			h.intern(packedGroupWord(key, width), d.n+i)
		}
	}
	return h
}

// Use the high product bits so that keys sharing all twelve direct-index
// bits still spread across buckets. Bound each lookup to one vector probe
// and, for a full bucket, one ordinary Go map lookup.
func (h *groupHash) intern(word uint64, next int) int {
	if h.prefix != 0 {
		delta := word - h.base
		if delta < uint64(h.prefix) {
			return int(delta)
		}
		// A gap, an out-of-order key or a NULL freezes the prefix.
		if next == h.prefix && delta == uint64(next) {
			h.prefix++
			return next
		}
	}
	var bucket, at, lane, lanes int
	switch {
	case h.words32 != nil:
		bucket = int(uint32(word) * 0x9e3779b9 >> h.shift)
		key := simd.BroadcastUint32s(uint32(word))
		lanes = key.Len()
		at = bucket * lanes
		lane = simd.LoadUint32s(h.words32[at:]).Equal(key).TrailingZeros()
	case h.words16 != nil:
		bucket = int(uint32(word) * 0x9e3779b9 >> h.shift)
		key := simd.BroadcastUint16s(uint16(word))
		lanes = key.Len()
		at = bucket * lanes
		lane = simd.LoadUint16s(h.words16[at:]).Equal(key).TrailingZeros()
	default:
		bucket = int(word * 0x9e3779b97f4a7c15 >> h.shift)
		key := simd.BroadcastUint64s(word)
		lanes = key.Len()
		at = bucket * lanes
		lane = simd.LoadUint64s(h.words64[at:]).Equal(key).TrailingZeros()
	}
	n := h.used[bucket]
	if lane < n {
		return h.ids[at+lane]
	}
	if n < lanes {
		if h.words32 != nil {
			h.words32[at+n] = uint32(word)
		} else if h.words16 != nil {
			h.words16[at+n] = uint16(word)
		} else {
			h.words64[at+n] = word
		}
		h.ids[at+n] = next
		h.used[bucket]++
		return next
	}
	if id, ok := h.overflow[word]; ok {
		return id
	}
	if h.overflow == nil {
		h.overflow = make(map[uint64]int)
	}
	h.overflow[word] = next
	return next
}
