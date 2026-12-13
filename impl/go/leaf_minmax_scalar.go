//go:build !goexperiment.simd

package jed

func leafMinMax32(body []byte) (uint32, uint32) {
	return scalarMinMax32(body)
}
