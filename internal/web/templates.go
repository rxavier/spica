package web

import (
	"bytes"
	"embed"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"reflect"
	"strconv"
	"strings"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static/*
var staticFS embed.FS

// templateFuncs implements the Jinja filters/globals the translated templates
// need. See templates/NOTES.md.
var templateFuncs = template.FuncMap{
	"comma":     comma,
	"join":      join,
	"urlencode": urlencode,
	"replace":   func(s, old, new string) string { return strings.ReplaceAll(s, old, new) },
	"slice16":   slice16,
	"add":       func(a, b int) int { return a + b },
	"sub":       func(a, b int) int { return a - b },
	"hasPrefix": func(s, prefix string) bool { return strings.HasPrefix(s, prefix) },
	"hasSuffix": func(s, suffix string) bool { return strings.HasSuffix(s, suffix) },
	"contains":  contains,
	"eqAny":     eqAny,
	"get":       getMap,
	"printf3":   printf3,
}

var baseTpl = template.Must(
	template.New("base.html").Funcs(templateFuncs).ParseFS(
		templateFS, "templates/base.html", "templates/_*.html",
	),
)

var pageNames = []string{
	"station.html",
	"login.html",
	"admin_stations.html",
	"admin_genres.html",
	"admin_library.html",
	"admin_queue.html",
	"admin_station.html",
}

var pages = loadPages()

func loadPages() map[string]*template.Template {
	out := make(map[string]*template.Template, len(pageNames))
	for _, name := range pageNames {
		clone := template.Must(baseTpl.Clone())
		out[name] = template.Must(clone.ParseFS(templateFS, "templates/"+name))
	}
	return out
}

func comma(v any) string {
	n, ok := asInt64(v)
	if !ok {
		return fmt.Sprint(v)
	}
	s := strconv.FormatInt(n, 10)
	neg := ""
	if strings.HasPrefix(s, "-") {
		neg = "-"
		s = s[1:]
	}
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return neg + b.String()
}

func asInt64(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int8:
		return int64(x), true
	case int16:
		return int64(x), true
	case int32:
		return int64(x), true
	case int64:
		return x, true
	case uint:
		return int64(x), true
	case uint64:
		return int64(x), true
	case uint32:
		return int64(x), true
	case float64:
		if x == float64(int64(x)) {
			return int64(x), true
		}
	case float32:
		if x == float32(int64(x)) {
			return int64(x), true
		}
	}
	return 0, false
}

func join(sep string, items any) string {
	if items == nil {
		return ""
	}
	rv := reflect.ValueOf(items)
	if rv.Kind() == reflect.Slice || rv.Kind() == reflect.Array {
		parts := make([]string, rv.Len())
		for i := 0; i < rv.Len(); i++ {
			parts[i] = pyStr(rv.Index(i).Interface())
		}
		return strings.Join(parts, sep)
	}
	return pyStr(items)
}

func urlencode(s string) string {
	return queryEscapePython(s)
}

func slice16(s string) string {
	runes := []rune(s)
	if len(runes) > 16 {
		return string(runes[:16])
	}
	return s
}

func contains(list any, item any) bool {
	if list == nil {
		return false
	}
	rv := reflect.ValueOf(list)
	switch rv.Kind() {
	case reflect.Slice, reflect.Array:
		for i := 0; i < rv.Len(); i++ {
			if valuesEqual(rv.Index(i).Interface(), item) {
				return true
			}
		}
	}
	return false
}

func eqAny(v any, opts ...any) bool {
	for _, opt := range opts {
		if valuesEqual(v, opt) {
			return true
		}
	}
	return false
}

func valuesEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if as, ok := a.(string); ok {
		if bs, ok := b.(string); ok {
			return as == bs
		}
		return false
	}
	if af, ok := asFloat(a); ok {
		if bf, ok := asFloat(b); ok {
			return af == bf
		}
	}
	return reflect.DeepEqual(a, b)
}

func getMap(m map[string]any, key string, fallback ...any) any {
	if m != nil {
		if v, ok := m[key]; ok {
			return v
		}
	}
	if len(fallback) > 0 {
		return fallback[0]
	}
	return nil
}

func printf3(v any) string {
	f, ok := asFloat(v)
	if !ok {
		f = 0
	}
	return fmt.Sprintf("%.3f", f)
}

func renderHTML(w http.ResponseWriter, status int, tpl *template.Template, name string, data any) {
	var buf bytes.Buffer
	if err := tpl.ExecuteTemplate(&buf, name, data); err != nil {
		log.Printf("web: template %s: %v", name, err)
		http.Error(w, "template error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func renderPage(w http.ResponseWriter, r *http.Request, status int, name string, data map[string]any) {
	tpl, ok := pages[name]
	if !ok {
		http.Error(w, "unknown page", http.StatusInternalServerError)
		return
	}
	if data == nil {
		data = map[string]any{}
	}
	if _, ok := data["here"]; !ok {
		data["here"] = r.URL.Path
	}
	renderHTML(w, status, tpl, name, data)
}

func renderFragment(w http.ResponseWriter, r *http.Request, name string, data any) {
	if m, ok := data.(map[string]any); ok {
		if _, ok := m["here"]; !ok {
			m["here"] = r.URL.Path
		}
	}
	w.Header().Set("X-Spica-Fragment", "1")
	renderHTML(w, http.StatusOK, baseTpl, name, data)
}
