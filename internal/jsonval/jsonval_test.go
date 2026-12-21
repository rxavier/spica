package jsonval

import (
	"encoding/json"
	"testing"
)

func TestTruthyAndString(t *testing.T) {
	if Truthy(nil) || Truthy("") || Truthy(0) || Truthy(false) || Truthy(json.Number("0")) {
		t.Fatal("zero values should be falsy")
	}
	if !Truthy("x") || !Truthy(1.5) || !Truthy(true) || !Truthy([]string{"a"}) {
		t.Fatal("non-zero values should be truthy")
	}
	if String(nil) != "" || String("x") != "x" || String(3) != "3" {
		t.Fatal("unexpected String results")
	}
}

func TestMapString(t *testing.T) {
	m := map[string]any{"s": "x", "n": 3.0, "nil": nil}
	if MapString(m, "s") != "x" || MapString(m, "n") != "" || MapString(m, "nil") != "" || MapString(m, "missing") != "" {
		t.Fatal("unexpected MapString results")
	}
}

func TestPyString(t *testing.T) {
	cases := []struct {
		v    any
		want string
	}{
		{nil, ""},
		{"x", "x"},
		{true, "True"},
		{false, "False"},
		{json.Number("12.5"), "12.5"},
		{float64(3), "3"},
		{float64(1.5), "1.5"},
		{float32(0.25), "0.25"},
		{int(7), "7"},
		{int64(-8), "-8"},
		{[]byte("hi"), "hi"},
	}
	for _, tc := range cases {
		if got := PyString(tc.v); got != tc.want {
			t.Errorf("PyString(%#v) = %q, want %q", tc.v, got, tc.want)
		}
	}
}
