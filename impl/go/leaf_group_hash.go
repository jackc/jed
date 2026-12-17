package jed

import (
	"math/bits"
	"simd"
)

// Limit the SIMD index and the largest rebuild. Overflow entries remain
// subject to the same group reservations and spill rules as bucket entries.
const maxGroupHashSlots32 = 1 << 16

// Each bucket holds one vector of full key words and a parallel slice of
// group ordinals. Occupied lanes are a prefix, so even the zero word
// (MinInt32) can be distinguished from an unused lane.
type groupHash32 struct {
	words    []uint32
	ids      []int
	used     []int
	shift    uint
	overflow map[uint32]int
}

// The first collision can occur in the middle of a batch. Rebuild from
// committed groups and provisional keys in the same ordinal order, so
// earlier rows in that batch keep their IDs. NULL has its own ordinal.
func newGroupHash32(groups []laneGroup, pending []Value) *groupHash32 {
	lanes := (simd.Uint32s{}).Len()
	buckets := 64
	for buckets*lanes < maxGroupHashSlots32 && buckets*lanes*3/4 < len(groups)+256 {
		buckets *= 2
	}
	h := &groupHash32{
		words: make([]uint32, buckets*lanes),
		ids:   make([]int, buckets*lanes),
		used:  make([]int, buckets),
		shift: uint(32 - bits.TrailingZeros(uint(buckets))),
	}
	for i := range groups {
		key := groups[i].key
		if !key.IsNull() {
			h.intern(uint32(key.num)^1<<31, i)
		}
	}
	for i, key := range pending {
		if !key.IsNull() {
			h.intern(uint32(key.num)^1<<31, len(groups)+i)
		}
	}
	return h
}

// Use the high product bits so that keys sharing all twelve direct-index
// bits still spread across buckets. Bound each lookup to one vector probe
// and, for a full bucket, one ordinary Go map lookup.
func (h *groupHash32) intern(word uint32, next int) int {
	bucket := word * 0x9e3779b9 >> h.shift
	key := simd.BroadcastUint32s(word)
	at := int(bucket) * key.Len()
	n := h.used[bucket]
	lane := simd.LoadUint32s(h.words[at:]).Equal(key).TrailingZeros()
	if lane < n {
		return h.ids[at+lane]
	}
	if n < key.Len() {
		h.words[at+n] = word
		h.ids[at+n] = next
		h.used[bucket]++
		return next
	}
	if id, ok := h.overflow[word]; ok {
		return id
	}
	if h.overflow == nil {
		h.overflow = make(map[uint32]int)
	}
	h.overflow[word] = next
	return next
}
