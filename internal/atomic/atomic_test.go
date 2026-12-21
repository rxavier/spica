package atomic

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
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

func TestWriteUsesUniqueTempAndLeavesFixedNameAlone(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "target")
	fixed := path + ".tmp"
	if err := os.WriteFile(fixed, []byte("other writer"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, "new", nil); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "new" {
		t.Fatalf("target=%q err=%v", data, err)
	}
	data, err = os.ReadFile(fixed)
	if err != nil || string(data) != "other writer" {
		t.Fatalf("fixed temp was disturbed: %q err=%v", data, err)
	}
}

func TestConcurrentWritesAreWholeAndClean(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "shared")
	const writers = 32
	values := make([]string, writers)
	for i := range values {
		values[i] = strings.Repeat(fmt.Sprintf("%02d", i), 512)
	}
	var wg sync.WaitGroup
	errCh := make(chan error, writers)
	start := make(chan struct{})
	for i := 0; i < writers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			if err := Write(path, values[i], nil); err != nil {
				errCh <- err
			}
		}(i)
	}
	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent write: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	matched := false
	for _, value := range values {
		if string(data) == value {
			matched = true
			break
		}
	}
	if !matched {
		t.Fatalf("final content is torn or unexpected (%d bytes)", len(data))
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != "shared" {
			t.Fatalf("leftover temp file %q", entry.Name())
		}
	}
}

func TestWriteCleansTempOnRenameFailure(t *testing.T) {
	dir := t.TempDir()
	// A directory at the destination makes os.Rename fail after the temp file
	// has been written.
	path := filepath.Join(dir, "target")
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Write(path, "data", nil); err == nil {
		t.Fatal("write over a directory should fail")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		if entry.Name() != "target" {
			t.Fatalf("temp file left behind after rename failure: %q", entry.Name())
		}
	}
}
