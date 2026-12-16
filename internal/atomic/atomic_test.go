package atomic

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWriteModeAndReplace(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "secret")
	mode := os.FileMode(0o600)
	if err := Write(path, "one", &mode); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", info.Mode().Perm())
	}
	if err := Write(path, "two", &mode); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if string(data) != "two" {
		t.Fatalf("content %q", data)
	}
}
