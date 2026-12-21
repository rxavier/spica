package web

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

// pyStr mirrors Python's str() for the JSON-shaped values this package passes
// around (strings, numbers, bools, nil).
func pyStr(v any) string {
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

func asFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case nil:
		return 0, false
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int8:
		return float64(x), true
	case int16:
		return float64(x), true
	case int32:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint:
		return float64(x), true
	case uint32:
		return float64(x), true
	case uint64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	case bool:
		if x {
			return 1, true
		}
		return 0, true
	}
	return 0, false
}

func asInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	case float32:
		return int(x), true
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n), true
		}
		if f, err := x.Float64(); err == nil {
			return int(f), true
		}
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		return n, err == nil
	}
	return 0, false
}

func intOrZero(v any) int {
	if n, ok := asInt(v); ok {
		return n
	}
	return 0
}

func anyStringSlice(v any) []string {
	switch x := v.(type) {
	case nil:
		return nil
	case []string:
		return append([]string(nil), x...)
	case []any:
		out := make([]string, 0, len(x))
		for _, item := range x {
			out = append(out, pyStr(item))
		}
		return out
	case string:
		if x == "" {
			return nil
		}
		return []string{x}
	}
	return nil
}

func truncRunes(s string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(s) <= limit {
		return s
	}
	runes := []rune(s)
	return string(runes[:limit])
}

func queryEscapePython(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

// pyQuote mirrors urllib.parse.quote(s) (safe="/").
func pyQuote(s string) string {
	q := queryEscapePython(s)
	return strings.ReplaceAll(q, "%2F", "/")
}

func queryMap(r *http.Request) map[string]string {
	out := map[string]string{}
	for key, vals := range r.URL.Query() {
		if len(vals) > 0 {
			out[key] = vals[0]
		}
	}
	return out
}

func queryFirst(r *http.Request, key string) string {
	return r.URL.Query().Get(key)
}

func queryInt(r *http.Request, key string, def int) int {
	raw := strings.TrimSpace(r.URL.Query().Get(key))
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return n
}

func parseURLForm(r *http.Request) error {
	return r.ParseForm()
}

func parseMultipartForm(r *http.Request) error {
	return r.ParseMultipartForm(8 << 20)
}

// postValues returns body form values (never query parameters), matching
// FastAPI's Form(...). Multipart values are read from MultipartForm.Value.
func postValues(r *http.Request, key string) []string {
	if r.MultipartForm != nil {
		if vals, ok := r.MultipartForm.Value[key]; ok {
			return vals
		}
	}
	if r.PostForm != nil {
		return r.PostForm[key]
	}
	return nil
}

func postValue(r *http.Request, key string) string {
	vals := postValues(r, key)
	if len(vals) == 0 {
		return ""
	}
	return vals[0]
}

// jsonValue is a small helper for maps stored in JSON-decoded form.
func jsonMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return map[string]any{}
}
