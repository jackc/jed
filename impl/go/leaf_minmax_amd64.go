//go:build goexperiment.simd

package jed

import "simd/archsimd"

// Go 1.27 leaves the upper registers dirty on return from a wide SIMD loop.
// The surrounding Go code uses legacy SSE instructions on baseline amd64.
func finishMinMaxVector() {
	if archsimd.X86.AVX() {
		archsimd.ClearAVXUpperBits()
	}
}
