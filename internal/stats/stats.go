// Package stats holds the small summary statistics shared by audit, compare
// and picker.
package stats

import "slices"

// Mean returns the arithmetic mean, or 0 for an empty slice.
func Mean(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	s := 0.0
	for _, v := range values {
		s += v
	}
	return s / float64(len(values))
}

// Median returns the median, or 0 for an empty slice, without mutating values.
func Median(values []float64) float64 {
	if len(values) == 0 {
		return 0
	}
	c := slices.Clone(values)
	slices.Sort(c)
	n := len(c)
	if n%2 == 1 {
		return c[n/2]
	}
	return (c[n/2-1] + c[n/2]) / 2
}

// MedianInt returns the median of ints, or 0 for an empty slice, without
// mutating values.
func MedianInt(values []int) float64 {
	if len(values) == 0 {
		return 0
	}
	c := slices.Clone(values)
	slices.Sort(c)
	n := len(c)
	if n%2 == 1 {
		return float64(c[n/2])
	}
	return (float64(c[n/2-1]) + float64(c[n/2])) / 2
}
