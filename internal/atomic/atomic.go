// Package atomic writes files so readers never see half a file.
package atomic

import (
	"io"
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
	return writeFile(path, []byte(text), mode)
}

func writeFile(path string, data []byte, mode *os.FileMode) error {
	tmp := TempPath(path)
	_ = os.Remove(tmp)
	perm := os.FileMode(0o644)
	if mode != nil {
		perm = *mode
	}
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := io.WriteString(f, string(data)); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if mode != nil {
		if err := os.Chmod(tmp, *mode); err != nil {
			_ = os.Remove(tmp)
			return err
		}
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// WriteBytes is Write for raw bytes.
func WriteBytes(path string, data []byte, mode *os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return writeFile(path, data, mode)
}
