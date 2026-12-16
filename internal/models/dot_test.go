package models

import "testing"

func TestDotMatchesGeneric(t *testing.T) {
	a := make([]float32, 1000)
	b := make([]float32, 1000)
	for i := range a {
		a[i] = float32(i%17) * 0.25
		b[i] = float32(i%13) * -0.125
	}
	want := dotGeneric(a, b)
	got := dot32(a, b)
	d := got - want
	if d < 0 {
		d = -d
	}
	if d > 1e-3 {
		t.Fatalf("dot32=%v generic=%v diff=%v", got, want, d)
	}
	for _, n := range []int{0, 1, 3, 7, 8, 15, 16, 31, 32, 33, 255, 256, 377, 768} {
		want := dotGeneric(a[:n], b[:n])
		got := dot32(a[:n], b[:n])
		diff := got - want
		if diff < 0 {
			diff = -diff
		}
		if diff > 1e-2 {
			t.Fatalf("n=%d got %v want %v", n, got, want)
		}
	}
}

func BenchmarkDot256(b *testing.B) {
	a := make([]float32, 256)
	c := make([]float32, 256)
	for i := range a {
		a[i] = float32(i) * 0.001
		c[i] = float32(i) * 0.002
	}
	b.ReportAllocs()
	b.ResetTimer()
	var s float32
	for i := 0; i < b.N; i++ {
		s += dot32(a, c)
	}
	if s == 12345 {
		b.Fatal(s)
	}
}

func BenchmarkDot768(b *testing.B) {
	a := make([]float32, 768)
	c := make([]float32, 768)
	for i := range a {
		a[i] = float32(i) * 0.001
		c[i] = float32(i) * 0.002
	}
	b.ReportAllocs()
	b.ResetTimer()
	var s float32
	for i := 0; i < b.N; i++ {
		s += dot32(a, c)
	}
	if s == 12345 {
		b.Fatal(s)
	}
}
