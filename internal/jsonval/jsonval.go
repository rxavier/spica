// Package jsonval holds the value-coercion helpers shared by JSON-facing
// packages (queue, icecast and ledger).
package jsonval

import (
	"encoding/json"
	"fmt"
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
