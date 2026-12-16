// Package atomic writes files so readers never see half a file.
package atomic

import (
	"os"
	"path/filepath"
)

// TempPath is the temporary name a write to path uses: full name plus ".tmp".
func TempPath(path string) string {
	return filepath.Join(filepath.Dir(path), filepath.Base(path)+".tmp")
}

// Write replaces path with text, optionally setting the file mode first.
func Write(path, text string, mode *os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := TempPath(path)
	if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil {
		return err
	}
	if mode != nil {
		if err := os.Chmod(tmp, *mode); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	return os.Rename(tmp, path)
}

// WriteBytes is Write for raw bytes.
func WriteBytes(path string, data []byte, mode *os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := TempPath(path)
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	if mode != nil {
		if err := os.Chmod(tmp, *mode); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	return os.Rename(tmp, path)
}
