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
