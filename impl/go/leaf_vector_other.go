//go:build go1.28 && goexperiment.simd && !amd64

package jed

func finishLeafVector() {}
