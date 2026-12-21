package pool

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/rxavier/spica/internal/config"
)

var poolLocks sync.Map // map[string]*sync.Mutex keyed by pool file path

func lockPath(st *config.Station) string {
	return st.PoolFile() + ".lock"
}

// lockPool serializes a pool read-modify-write across goroutines in this process
// and across processes sharing the state directory. Callers must call the
// returned unlock function.
func lockPool(st *config.Station) (func(), error) {
	value, _ := poolLocks.LoadOrStore(st.PoolFile(), &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	path := lockPath(st)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		mu.Unlock()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		mu.Unlock()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err == nil {
			break
		}
		if errors.Is(err, syscall.EINTR) {
			continue
		}
		_ = f.Close()
		mu.Unlock()
		return nil, fmt.Errorf("lock %s: %w", path, err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
		mu.Unlock()
	}, nil
}
