// Package names holds identity normalisation helpers shared across Spica.
package names

import (
	"crypto/md5"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"unicode"

	"golang.org/x/crypto/blake2b"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

var caser = cases.Fold()

func caseFold(s string) string { return caser.String(s) }

var foldMap = map[rune]string{
	'ł': "l", 'Ł': "L", 'ø': "o", 'Ø': "O", 'đ': "d", 'Đ': "D", 'ð': "d",
	'æ': "ae", 'Æ': "AE", 'œ': "oe", 'Œ': "OE", 'ß': "ss", 'þ': "th", 'ı': "i",
}

var quoteMap = map[rune]rune{'’': '\'', '‘': '\'', '`': '\'', '´': '\''}
var dashMap = map[rune]rune{'‐': '-', '‑': '-', '‒': '-', '–': '-', '—': '-', '−': '-'}

// NameKey reduces a name to what it says, not how it was typed.
func NameKey(name string) string {
	text := norm.NFKD.String(name)
	var b strings.Builder
	for _, r := range text {
		if unicode.Is(unicode.Mn, r) {
			continue
		}
		if q, ok := quoteMap[r]; ok {
			r = q
		} else if d, ok := dashMap[r]; ok {
			r = d
		}
		b.WriteRune(r)
	}
	return strings.Join(strings.Fields(caseFold(b.String())), " ")
}

// Norm compares titles the way Icecast mangles them: letters and digits only.
func Norm(text string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(text) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// NormLoose is Norm with extended Latin folded to ASCII.
func NormLoose(text string) string {
	var b strings.Builder
	for _, r := range text {
		if rep, ok := foldMap[r]; ok {
			b.WriteString(rep)
		} else {
			b.WriteRune(r)
		}
	}
	return Norm(b.String())
}

// WildcardMatch handles Icecast replacing a character it cannot carry with "*".
func WildcardMatch(mangled, candidate string) bool {
	a := []rune(caseFold(mangled))
	b := []rune(caseFold(candidate))
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	for i := range a {
		x, y := a[i], b[i]
		if x == y {
			continue
		}
		if unicode.IsLetter(x) || unicode.IsDigit(x) {
			return false
		}
	}
	return true
}

// SeedKey is a stable sort key for key inside one pick's seed.
func SeedKey(seed int64, key string) []byte {
	h, _ := blake2b.New(8, nil)
	fmt.Fprintf(h, "%d|%s", seed, key)
	return h.Sum(nil)
}

func MD5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

func SHA256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
