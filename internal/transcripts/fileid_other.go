//go:build !unix

package transcripts

import "os"

// fileID has no portable answer here; the size and anchor checks still catch a
// file whose content was replaced.
func fileID(os.FileInfo) (dev, ino uint64) { return 0, 0 }
