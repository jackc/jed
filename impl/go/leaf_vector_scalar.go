//go:build !goexperiment.simd

package jed

func leafMinMax32(body []byte) (uint32, uint32) {
	return scalarMinMax32(body)
}

func leafRange32(body []byte, f rangeFold32) (int, int64) {
	return scalarRange32(body, f)
}
