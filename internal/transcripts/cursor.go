package transcripts

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"log"
	"maps"
	"os"
	"strconv"
	"unicode/utf8"

	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
)

// anchorBytes is how much before the offset is hashed.
//
// A byte offset alone is not enough: a client may rewrite the end of a
// transcript in place. The cursor therefore stores a hash of the bytes just
// before its offset and checks it on every use; anything that does not match
// means starting again from the beginning, so the answer is slow rather than
// wrong.
const anchorBytes = 4096

// What Advance reports: the cursor held, or why everything was read again.
const (
	OutcomeOK    = "ok"
	RescanRecipe = "rescan_recipe"
	RescanInode  = "rescan_inode"
	RescanShrunk = "rescan_shrunk"
	RescanAnchor = "rescan_anchor"
)

// Fold takes one complete line, newline included, into state. It may keep the
// line.
//
// State is what JSON can hold. After LoadCursor a whole number is an int, a
// list a []any and an object a map[string]any.
type Fold func(state map[string]any, line []byte)

// Cursor is a verified position in an append-only file together with the
// result of folding everything before it.
type Cursor struct {
	Recipe       string         `json:"recipe"`        // names the fold and its version
	Offset       int64          `json:"offset"`        // bytes consumed; always at a line boundary
	AnchorSHA256 string         `json:"anchor_sha256"` // hash of the bytes ending at Offset
	AnchorLen    int64          `json:"anchor_len"`
	Dev          uint64         `json:"dev"`
	Ino          uint64         `json:"ino"`
	Size         int64          `json:"size"`
	State        map[string]any `json:"state"`
}

func anchor(f *os.File, offset int64) (string, int64, error) {
	length := min(offset, anchorBytes)
	h := sha256.New()
	if _, err := io.Copy(h, io.NewSectionReader(f, offset-length, length)); err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), length, nil
}

func reasonToRescan(f *os.File, info os.FileInfo, c *Cursor, recipe string) (string, error) {
	if c.Recipe != recipe {
		return RescanRecipe, nil
	}
	if dev, ino := fileID(info); c.Dev != dev || c.Ino != ino {
		return RescanInode, nil
	}
	if info.Size() < c.Offset {
		return RescanShrunk, nil
	}
	if c.Offset < 0 {
		return RescanAnchor, nil
	}
	sum, length, err := anchor(f, c.Offset)
	if err != nil {
		return "", err
	}
	if sum != c.AnchorSHA256 || length != c.AnchorLen {
		return RescanAnchor, nil
	}
	return "", nil
}

// Advance feeds fold the complete lines added to path since cursor, which is
// nil on the first call and is not modified (its state is copied one level
// deep). An unfinished last line is left for the next call.
//
// It returns the new cursor and OutcomeOK, or the reason everything was read
// again.
func Advance(path string, cursor *Cursor, fold Fold, recipe string) (*Cursor, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, "", err
	}
	outcome := OutcomeOK
	if cursor != nil {
		why, err := reasonToRescan(f, info, cursor, recipe)
		if err != nil {
			return nil, "", err
		}
		if why != "" {
			cursor, outcome = nil, why
		}
	}
	next := &Cursor{Recipe: recipe, Size: info.Size(), State: map[string]any{}}
	next.Dev, next.Ino = fileID(info)
	if cursor != nil {
		next.Offset = cursor.Offset
		maps.Copy(next.State, cursor.State)
	}
	if _, err := f.Seek(next.Offset, io.SeekStart); err != nil {
		return nil, "", err
	}
	r := bufio.NewReaderSize(f, 1<<16)
	for {
		line, err := r.ReadBytes('\n')
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, "", err
		}
		next.Offset += int64(len(line))
		fold(next.State, line)
	}
	next.AnchorSHA256, next.AnchorLen, err = anchor(f, next.Offset)
	if err != nil {
		return nil, "", err
	}
	return next, outcome, nil
}

// LoadCursor returns the cursor saved at path, or nil when there is none that
// can be used; the next Advance then starts over.
//
// A file that does not hold a JSON object is moved aside, never deleted. One
// that cannot be read is left alone: that is a permission or I/O problem, not
// corruption.
func LoadCursor(path string) *Cursor {
	raw, err := os.ReadFile(path)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			log.Printf("ai-houkai: cannot read %s: %v", path, err)
		}
		return nil
	}
	var o *object
	if utf8.Valid(raw) {
		if v, err := parseJSON(string(raw)); err == nil {
			o, _ = v.(*object)
		}
	}
	if o == nil {
		sidecar.Quarantine(path)
		return nil
	}
	return cursorFrom(o)
}

// cursorFrom refuses an unknown field: another version wrote it, and its state
// may not mean the same.
func cursorFrom(o *object) *Cursor {
	if !o.has("recipe") {
		return nil
	}
	c := &Cursor{State: map[string]any{}}
	for _, k := range o.keys {
		v := o.get(k)
		ok := false
		switch k {
		case "recipe":
			c.Recipe, ok = v.(string)
		case "anchor_sha256":
			c.AnchorSHA256, ok = v.(string)
		case "offset":
			c.Offset, ok = toInt64(v)
		case "anchor_len":
			c.AnchorLen, ok = toInt64(v)
		case "size":
			c.Size, ok = toInt64(v)
		case "dev":
			c.Dev, ok = toUint64(v)
		case "ino":
			c.Ino, ok = toUint64(v)
		case "state":
			c.State, ok = plain(v).(map[string]any)
		}
		if !ok {
			return nil
		}
	}
	return c
}

func toInt64(v any) (int64, bool) {
	n, ok := v.(integer)
	i, err := strconv.ParseInt(string(n), 10, 64)
	return i, ok && err == nil
}

func toUint64(v any) (uint64, bool) {
	n, ok := v.(integer)
	i, err := strconv.ParseUint(string(n), 10, 64)
	return i, ok && err == nil
}

// plain converts a parsed value to ordinary Go types.
func plain(v any) any {
	switch v := v.(type) {
	case integer:
		if n, err := strconv.Atoi(string(v)); err == nil {
			return n
		}
		return json.Number(v)
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = plain(e)
		}
		return out
	case *object:
		out := make(map[string]any, len(v.keys))
		for k, e := range v.values {
			out[k] = plain(e)
		}
		return out
	}
	return v
}

// SaveCursor atomically replaces path, so a crash leaves the old cursor or the
// new one.
func SaveCursor(path string, c *Cursor) error {
	out := *c
	if out.State == nil {
		out.State = map[string]any{}
	}
	return sidecar.WriteJSON(path, out)
}
