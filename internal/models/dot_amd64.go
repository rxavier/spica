//go:build amd64

package models

import "golang.org/x/sys/cpu"

// dotAVX2 is implemented in dot_amd64.s.
func dotAVX2(a, b []float32) float32

// gemm1x4AVX2 is implemented in gemm_amd64.s.
func gemm1x4AVX2(x, w0, w1, w2, w3 *float32, n int, out *float32)

func init() {
	if cpu.X86.HasAVX2 && cpu.X86.HasFMA {
		dotImpl = dotAVX2
		gemm1x4Impl = func(x, w0, w1, w2, w3 []float32, out []float32) {
			gemm1x4AVX2(&x[0], &w0[0], &w1[0], &w2[0], &w3[0], len(x), &out[0])
		}
	}
}
