//go:build !linux

package models

import (
	"fmt"
	"os"
)

// weightsStamp falls back to mtime and size on platforms without Linux's
// ctime/inode stat fields; the verified-settle rule still guards same-tick
// rewrites.
func weightsStamp(info os.FileInfo) string {
	return fmt.Sprintf("%d:%d", info.ModTime().UnixNano(), info.Size())
}
