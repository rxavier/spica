// Package jsonval holds the value-coercion helpers shared by JSON-facing
// packages (queue, icecast and ledger).
package jsonval

import (
	"encoding/json"
	"fmt"
	"strconv"
)

// Truthy reports whether a decoded JSON value counts as present.
func Truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case float32:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case json.Number:
		f, err := x.Float64()
		return err == nil && f != 0
	case []string:
		return len(x) > 0
	case []any:
		return len(x) > 0
	case []map[string]any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	case map[string]float64:
		return len(x) > 0
	default:
		return true
	}
}

// MapString returns m[key] when it is a string, else "".
func MapString(m map[string]any, key string) string {
	s, _ := m[key].(string)
	return s
}

// String renders a JSON value as a string, with nil as the empty string.
func String(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}

// PyString mirrors Python's str() for JSON-shaped values: bools render as
// True/False, numbers use Python-style formatting, and nil is empty.
func PyString(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case bool:
		if x {
			return "True"
		}
		return "False"
	case float64:
		return strconv.FormatFloat(x, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(x), 'f', -1, 32)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case json.Number:
		return x.String()
	case []byte:
		return string(x)
	default:
		return fmt.Sprint(x)
	}
}
