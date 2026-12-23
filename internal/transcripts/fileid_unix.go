//go:build unix

package transcripts

import (
	"os"
	"syscall"
)

// fileID returns what tells a file from another one put at its path.
func fileID(info os.FileInfo) (dev, ino uint64) {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(st.Dev), uint64(st.Ino)
	}
	return 0, 0
}
