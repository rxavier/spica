package config

import (
	"encoding/xml"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// IsPlaceholderPassword reports whether an Icecast password value is unset or
// still the example placeholder from deploy/.env.example.
func IsPlaceholderPassword(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "change me", "changeme":
		return true
	}
	return false
}

// IcecastSourcePassword resolves the mixer's Icecast source password: the
// environment first, else config/icecast.xml. It fails closed instead of
// returning an empty password.
func IcecastSourcePassword() (string, error) {
	if value := os.Getenv("ICECAST_SOURCE_PASSWORD"); !IsPlaceholderPassword(value) {
		return strings.TrimSpace(value), nil
	}
	path := filepath.Join(ConfigDir, "icecast.xml")
	data, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("ICECAST_SOURCE_PASSWORD is not set and %s could not be read: %w", path, err)
	}
	var doc struct {
		Authentication struct {
			SourcePassword string `xml:"source-password"`
		} `xml:"authentication"`
	}
	if err := xml.Unmarshal(data, &doc); err != nil {
		return "", fmt.Errorf("ICECAST_SOURCE_PASSWORD is not set and %s could not be parsed: %w", path, err)
	}
	password := strings.TrimSpace(doc.Authentication.SourcePassword)
	if IsPlaceholderPassword(password) {
		return "", fmt.Errorf("ICECAST_SOURCE_PASSWORD is not set and %s has no source-password", path)
	}
	return password, nil
}
