package models

// dotGeneric is the portable float32 dot product. The parallel accumulators
// break the dependency chain on the accumulator; the AVX2 implementation is
// selected at init when the CPU supports it.
func dotGeneric(a, b []float32) float32 {
	n := len(a)
	if len(b) < n {
		n = len(b)
	}
	var s0, s1, s2, s3 float32
	i := 0
	for ; i+7 < n; i += 8 {
		s0 += a[i] * b[i]
		s1 += a[i+1] * b[i+1]
		s2 += a[i+2] * b[i+2]
		s3 += a[i+3] * b[i+3]
		s0 += a[i+4] * b[i+4]
		s1 += a[i+5] * b[i+5]
		s2 += a[i+6] * b[i+6]
		s3 += a[i+7] * b[i+7]
	}
	s := (s0 + s1) + (s2 + s3)
	for ; i < n; i++ {
		s += a[i] * b[i]
	}
	return s
}

var dotImpl = dotGeneric

func dot32(a, b []float32) float32 {
	return dotImpl(a, b)
}

// gemm1x4Impl computes four dot products of x against four weight rows.
func gemm1x4Generic(x, w0, w1, w2, w3 []float32, out []float32) {
	out[0] = dotGeneric(x, w0)
	out[1] = dotGeneric(x, w1)
	out[2] = dotGeneric(x, w2)
	out[3] = dotGeneric(x, w3)
}

var gemm1x4Impl = gemm1x4Generic
