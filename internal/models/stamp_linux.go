//go:build linux

package models

import (
	"fmt"
	"os"
	"syscall"
)

// weightsStamp includes the inode and ctime so a same-tick rewrite of the
// weights file invalidates the verified-sha cache.
func weightsStamp(info os.FileInfo) string {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return fmt.Sprintf("%d:%d:%d:%d:%d",
			info.ModTime().UnixNano(), info.Size(), st.Ino, st.Ctim.Sec, st.Ctim.Nsec)
	}
	return fmt.Sprintf("%d:%d", info.ModTime().UnixNano(), info.Size())
}
