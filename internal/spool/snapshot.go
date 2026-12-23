package spool

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
)

var wakeupHead = regexp.MustCompile(`^<!-- ai-houkai wake-up, generated_at=(\d+) -->\n`)

// WakeupPath is where the start-of-session snapshot of a collection is kept.
func WakeupPath(storePath, collection string) string {
	return filepath.Join(sidecar.StoreParent(storePath),
		"wakeup."+sidecar.StoreKey(storePath, collection)+".md")
}

// WriteSnapshot replaces the snapshot; an empty text removes it.
func WriteSnapshot(storePath, collection, text string) error {
	path := WakeupPath(storePath, collection)
	if text == "" {
		return removeIfPresent(path)
	}
	return sidecar.WriteText(path, fmt.Sprintf(
		"<!-- ai-houkai wake-up, generated_at=%d -->\n%s", time.Now().Unix(), text))
}

// ReadSnapshot returns the snapshot text, or "" when it is absent, unmarked or
// older than maxAge.
func ReadSnapshot(storePath, collection string, maxAge time.Duration) string {
	data, err := os.ReadFile(WakeupPath(storePath, collection))
	if err != nil || !utf8.Valid(data) {
		return ""
	}
	raw := strings.ReplaceAll(strings.ReplaceAll(string(data), "\r\n", "\n"), "\r", "\n")
	head := wakeupHead.FindStringSubmatch(raw)
	if head == nil {
		return ""
	}
	made, err := strconv.ParseInt(head[1], 10, 64)
	if err != nil || seconds(time.Now())-float64(made) > maxAge.Seconds() {
		return ""
	}
	return raw[len(head[0]):]
}
