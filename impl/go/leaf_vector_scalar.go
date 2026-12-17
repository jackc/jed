//go:build !go1.28 || !goexperiment.simd

package jed

func leafMinMax32(body []byte) (uint32, uint32) {
	return scalarMinMax32(body)
}

func leafPresentMinMax(r *leafRun32, present *[32]byte, count int) (uint32, uint32) {
	return r.scalarMinMax(present, count)
}

func leafRange32(body []byte, f rangeFold32) (int, int64) {
	return scalarRange32(body, f)
}

func leafNullableRange(r *leafRun32, f rangeFold32, match *[32]byte) (int, int64) {
	return r.scalarNullableRange(f, match, 0)
}

func leafOffsetMinMax(body []byte, width int) (uint32, uint32) {
	return scalarOffsetMinMax(body, width)
}

func leafOffsetRange(body []byte, width int, f rangeFold32) (int, uint32) {
	return scalarOffsetRange(body, width, f)
}

func leafCrossSum32(filter, values []byte, f rangeFold32) (int, int64) {
	return scalarCrossSum32(filter, values, f)
}

func leafOffsetMatches(body []byte, w int, lo, span uint32, match []byte) {
	scalarOffsetMatches(body, w, lo, span, match)
}

func leafSelectedTotal(r *leafRun32, match *[32]byte, count int) int64 {
	return scalarSelectedTotal(r, match, 0)
}
