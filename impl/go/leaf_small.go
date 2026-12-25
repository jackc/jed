package jed

import (
	"encoding/binary"
	"simd"
)

// Group indexes and scatter reductions keep the original 16-bit words.
// A complete load of byte offsets covers twice as many rows as we extend.
func (r *paxRegion) unpack16(first, end int, dst *[256]uint16) {
	out := dst[:end-first]
	base := simd.BroadcastUint16s(uint16(r.forBase))
	n := base.Len()
	i := 0
	if !r.isFOR {
		body := r.body[2*first : 2*end]
		for ; i+n <= len(out); i += n {
			simd.LoadUint8s(body[2*i:]).ReshapeToUint16s().RotateAllLeft(8).Store(out[i:])
		}
		for ; i < len(out); i++ {
			out[i] = binary.BigEndian.Uint16(body[2*i:])
		}
		return
	}
	if r.forBW == 0 {
		for ; i+n <= len(out); i += n {
			base.Store(out[i:])
		}
	} else {
		for ; i+2*n <= len(out); i += n {
			simd.LoadUint8s(r.forOff[first+i:]).ExtendToUint16().Add(base).Store(out[i:])
		}
	}
	for ; i < len(out); i++ {
		out[i] = uint16(r.forBase + r.forAt(first+i))
	}
	for k := 0; r.exc != nil && k < len(r.exc.rows)/2; k++ {
		row := int(binary.BigEndian.Uint16(r.exc.rows[2*k:]))
		if row >= first && row < end {
			out[row-first] = uint16(r.exception32(k))
		}
	}
}
