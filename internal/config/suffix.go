package config

import (
	"regexp"
	"strings"
)

var safeSuffixRe = regexp.MustCompile(`^[A-Za-z0-9]{1,8}$`)

// SafeSuffix normalizes an audio file suffix from an untrusted source such as
// Subsonic metadata. Anything that is not a short alphanumeric extension is
// rejected so callers cannot be steered into path traversal via filepath.Join.
func SafeSuffix(value string) string {
	s := strings.TrimSpace(value)
	s = strings.TrimLeft(s, ".")
	if !safeSuffixRe.MatchString(s) {
		return ""
	}
	return s
}
