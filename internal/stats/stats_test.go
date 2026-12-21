package stats

import "testing"

func TestMean(t *testing.T) {
	if Mean(nil) != 0 {
		t.Fatal("empty mean should be 0")
	}
	if got := Mean([]float64{1, 2, 3, 4}); got != 2.5 {
		t.Fatalf("Mean = %v, want 2.5", got)
	}
}

func TestMedian(t *testing.T) {
	if Median(nil) != 0 {
		t.Fatal("empty median should be 0")
	}
	vals := []float64{3, 1, 2}
	if got := Median(vals); got != 2 {
		t.Fatalf("Median = %v, want 2", got)
	}
	if vals[0] != 3 {
		t.Fatal("Median mutated its input")
	}
	if got := Median([]float64{4, 1, 3, 2}); got != 2.5 {
		t.Fatalf("Median = %v, want 2.5", got)
	}
}

func TestMedianInt(t *testing.T) {
	if MedianInt(nil) != 0 {
		t.Fatal("empty median should be 0")
	}
	vals := []int{3, 1, 2}
	if got := MedianInt(vals); got != 2 {
		t.Fatalf("MedianInt = %v, want 2", got)
	}
	if vals[0] != 3 {
		t.Fatal("MedianInt mutated its input")
	}
	if got := MedianInt([]int{4, 1, 3, 2}); got != 2.5 {
		t.Fatalf("MedianInt = %v, want 2.5", got)
	}
}
