// Append-only audit journal for the memory store.
//
// One JSON object per line, gzipped on rotation. Writes are best-effort:
// a failure to journal never breaks the underlying memory operation. Use
// Journal.Read(...) to stream historical entries with filtering and
// MemoryStore.Undo(entry) to reverse a single operation.
package memory

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/encrypt"
	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
)

// JournalOp tags the kind of mutation that produced an entry. Free-form
// string so callers (reflect/decay/import) can introduce new ops.
type JournalOp = string

// JournalEntry is one line in the journal.
//
// Seq and CRC say where the entry sits and whether its line is still what was
// written, not what it says. Seq is 0 for an entry written before entries
// were numbered, or when the journal lock could not be taken. The field order
// is the order on the line: a numbered line starts with its number and ends
// with its checksum, so both can be read without parsing what lies between.
type JournalEntry struct {
	Seq    int64          `json:"seq,omitempty"`
	TS     float64        `json:"ts"`
	Op     JournalOp      `json:"op"`
	Actor  string         `json:"actor"`
	ID     string         `json:"id"`
	Before map[string]any `json:"before,omitempty"`
	After  map[string]any `json:"after,omitempty"`
	Meta   map[string]any `json:"meta"`
	Scope  string         `json:"scope,omitempty"`
	CRC    string         `json:"crc,omitempty"`
}

// clipRunes is the first n characters of s.
func clipRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// Summary returns a short human-readable description of the entry.
func (e JournalEntry) Summary() string {
	short := func(s string) string {
		if len(s) > 8 {
			return s[:8]
		}
		return s
	}
	clip := func(s string) string { return clipRunes(s, 60) }
	switch e.Op {
	case "remember":
		if e.After != nil {
			if t, _ := e.After["text"].(string); t != "" {
				return fmt.Sprintf("remember %s «%s»", short(e.ID), clip(t))
			}
		}
	case "forget":
		if e.Before != nil {
			if t, _ := e.Before["text"].(string); t != "" {
				return fmt.Sprintf("forget %s «%s»", short(e.ID), clip(t))
			}
		}
	case "supersede":
		if e.Meta != nil {
			if nid, _ := e.Meta["new_id"].(string); nid != "" {
				return fmt.Sprintf("supersede %s → %s", short(e.ID), short(nid))
			}
		}
	case "link", "unlink":
		dst, _ := e.Meta["dst_id"].(string)
		rel, _ := e.Meta["rel"].(string)
		return fmt.Sprintf("%s %s → %s (%s)", e.Op, short(e.ID), short(dst), rel)
	}
	return fmt.Sprintf("%s %s", e.Op, short(e.ID))
}

var (
	seqPrefix = []byte(`{"seq":`)
	crcMark   = []byte(`,"crc":"`)
)

// encodeJournalEntry is the one place an entry becomes a line (without the
// newline). A numbered entry ends with the CRC-32 of the line as it would be
// without the checksum.
func encodeJournalEntry(e JournalEntry) ([]byte, error) {
	e.CRC = ""
	line, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	if e.Seq > 0 {
		sum := crc32.ChecksumIEEE(line)
		line = append(line[:len(line)-1], fmt.Sprintf(`,"crc":"%08x"}`, sum)...)
	}
	return line, nil
}

// decodeJournalLine is the one place a line becomes an entry; false for a
// line cut short or damaged. Invalid UTF-8 is replaced, not refused: one
// damaged byte must not make the rest of the line unreadable.
func decodeJournalLine(line []byte) (JournalEntry, bool) {
	var e JournalEntry
	if err := json.Unmarshal(line, &e); err != nil || e.Op == "" {
		return JournalEntry{}, false
	}
	if e.Meta == nil {
		e.Meta = map[string]any{}
	}
	return e, true
}

// lineSeq is the number a line starts with, 0 when it has none.
func lineSeq(line []byte) int64 {
	if !bytes.HasPrefix(line, seqPrefix) {
		return 0
	}
	var n int64
	for i := len(seqPrefix); i < len(line); i++ {
		c := line[i]
		if c == ',' && i > len(seqPrefix) {
			return n
		}
		if c < '0' || c > '9' || n > math.MaxInt64/10-1 {
			return 0
		}
		n = n*10 + int64(c-'0')
	}
	return 0
}

// lineCRCOK says whether a numbered line still is what was written.
func lineCRCOK(line []byte) bool {
	at := bytes.LastIndex(line, crcMark)
	if at < 0 {
		return false
	}
	sum := crc32.ChecksumIEEE(append(append([]byte{}, line[:at]...), '}'))
	return string(line[at+len(crcMark):]) == fmt.Sprintf(`%08x"}`, sum)
}

// journalLock takes the cross-process lock beside the journal. A variable so
// a test can make it fail.
var journalLock = sidecar.Lock

// Journal is an append-only JSONL log with size-based gzip rotation.
//
// Every entry gets the next number of one sequence, shared by all stores and
// processes writing this file; a lock beside it (journal.lock) keeps two of
// them from taking the same one. Reads tolerate a torn last line (a crash
// mid-write) by skipping what does not parse.
type Journal struct {
	*journalFile
	// visible narrows what is read to the entries it accepts (a scope's
	// own); nil shows all. Writing and the bookkeeping are not narrowed.
	visible func(JournalEntry) bool
}

// journalFile is the journal on disk, shared by every view of it.
type journalFile struct {
	Path     string
	RotateMB int
	KeepDays int
	// Scope binds store readers/writers to one store path and collection.
	// Empty leaves raw journal reads available for legacy-log recovery.
	Scope string
	// cipher seals what is written and opens what is read; nil writes plain
	// lines (journal_seal.go).
	cipher *encrypt.Bound

	// mu guards the fields below: Head is called by goroutines that hold
	// neither the store nor the journal lock.
	mu               sync.Mutex
	writesSinceCheck int
	// The active file as this object last saw it, and its last number. While
	// file and size match, nobody else has appended.
	cachedInfo os.FileInfo
	cachedSeq  int64
	// The first number of a file never changes once it has one.
	firstSeqs map[string]int64
}

const (
	rotateCheckEvery = 256
	tailBlock        = 64 * 1024
)

// NewJournal constructs a Journal. The on-disk file is created lazily.
func NewJournal(path string, rotateMB, keepDays int) *Journal {
	if rotateMB <= 0 {
		rotateMB = 64
	}
	if keepDays <= 0 {
		keepDays = 90
	}
	return &Journal{journalFile: &journalFile{Path: path, RotateMB: rotateMB, KeepDays: keepDays}}
}

func (j *Journal) sibling(ext string) string {
	return strings.TrimSuffix(j.Path, filepath.Ext(j.Path)) + ext
}

// LockPath is the lock every writer of this journal file holds while it
// numbers and appends, rotates or rewrites.
func (j *Journal) LockPath() string { return j.sibling(".lock") }

// SeqPath holds the next number when the active file cannot say it (just
// rotated away, or the journal came out of a backup).
func (j *Journal) SeqPath() string { return j.sibling(".seq") }

// packLockPath serializes compressing a rotated file with Rewrite, which
// would otherwise replace a file the compressor is about to pack and unlink.
func (j *Journal) packLockPath() string { return j.sibling(".pack.lock") }

// Append writes one entry. All errors are logged, never returned, so a
// journal failure cannot break the underlying memory op.
func (j *Journal) Append(e JournalEntry) {
	j.AppendMany([]JournalEntry{e})
}

// AppendMany appends several entries under one lock and in one write,
// numbered in the order given. Failures are logged, not returned.
func (j *Journal) AppendMany(entries []JournalEntry) {
	if j == nil || j.Path == "" || len(entries) == 0 {
		return
	}
	if err := os.MkdirAll(filepath.Dir(j.Path), 0o755); err != nil {
		log.Printf("ai-houkai journal mkdir: %v", err)
		return
	}
	var first int64
	release, err := journalLock(j.LockPath())
	if err != nil {
		// The change it describes has already happened: an entry without a
		// number is better than none.
		log.Printf("ai-houkai journal entry not numbered: %v", err)
	} else {
		first = j.lastSeq() + 1
	}
	err = j.write(entries, first)
	if release != nil {
		release()
	}
	if err != nil {
		log.Printf("ai-houkai journal append: %v", err)
		return
	}

	j.mu.Lock()
	j.writesSinceCheck += len(entries)
	check := j.writesSinceCheck >= rotateCheckEvery
	if check {
		j.writesSinceCheck = 0
	}
	j.mu.Unlock()
	if check {
		if err := j.maybeRotate(); err != nil {
			log.Printf("ai-houkai journal rotate: %v", err)
		}
	}
}

// write appends the entries in one write, numbered from first (0: without
// numbers). The caller holds the journal lock unless first is 0.
func (j *Journal) write(entries []JournalEntry, first int64) error {
	var data []byte
	var last int64
	for i, e := range entries {
		e.Seq = 0
		if first > 0 {
			e.Seq = first + int64(i)
			last = e.Seq
		}
		if j.Scope != "" {
			e.Scope = j.Scope
		}
		line, err := j.encode(e)
		if err != nil {
			return err
		}
		data = append(append(data, line...), '\n')
	}
	f, err := os.OpenFile(j.Path, os.O_APPEND|os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if st, err := f.Stat(); err == nil {
		if st.Mode().Perm()&0o077 != 0 {
			_ = f.Chmod(0o600)
		}
		if st.Size() > 0 {
			var end [1]byte
			if _, err := f.ReadAt(end[:], st.Size()-1); err == nil && end[0] != '\n' {
				// A crash tore the last line; do not write onto it.
				data = append([]byte{'\n'}, data...)
			}
		}
	}
	if _, err := f.Write(data); err != nil {
		return err
	}
	st, err := f.Stat()
	j.mu.Lock()
	if err == nil && last > 0 {
		j.cachedInfo, j.cachedSeq = st, last
	} else {
		j.cachedInfo = nil
	}
	j.mu.Unlock()
	return nil
}

// linesBackward calls fn with (offset, line) of an open journal file, last
// line first, until fn returns false.
func linesBackward(f *os.File, fn func(offset int64, line []byte) bool) error {
	pos, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	var carry []byte
	for pos > 0 {
		step := min(int64(tailBlock), pos)
		pos -= step
		block := make([]byte, step, step+int64(len(carry)))
		if _, err := f.ReadAt(block, pos); err != nil && err != io.EOF {
			return err
		}
		block = append(block, carry...)
		end := len(block)
		for {
			cut := bytes.LastIndexByte(block[:end], '\n')
			if cut < 0 {
				break
			}
			if line := bytes.TrimSpace(block[cut+1 : end]); len(line) > 0 {
				if !fn(pos+int64(cut)+1, line) {
					return nil
				}
			}
			end = cut
		}
		// What is left began in the block before this one, or starts the file.
		carry = block[:end]
	}
	if line := bytes.TrimSpace(carry); len(line) > 0 {
		fn(0, line)
	}
	return nil
}

// lastSeq is the highest number given out so far.
func (j *Journal) lastSeq() int64 {
	st, err := os.Stat(j.Path)
	if err == nil && st.Size() > 0 {
		j.mu.Lock()
		known, seq := j.cachedInfo, j.cachedSeq
		j.mu.Unlock()
		if known != nil && os.SameFile(known, st) && known.Size() == st.Size() {
			return seq
		}
		if f, err := os.Open(j.Path); err == nil {
			var found int64
			_ = linesBackward(f, func(_ int64, line []byte) bool {
				found = lineSeq(line)
				return found == 0
			})
			_ = f.Close()
			if found > 0 {
				j.mu.Lock()
				j.cachedInfo, j.cachedSeq = st, found
				j.mu.Unlock()
				return found
			}
		}
	}
	// Nothing numbered here: rotated away, or from before numbering.
	if rec, _ := sidecar.ReadJSON(j.SeqPath()); rec != nil {
		if next, ok := rec["next"].(float64); ok && next == math.Trunc(next) {
			return int64(next) - 1
		}
	}
	archives := j.archives()
	if len(archives) == 0 {
		return 0
	}
	var highest int64
	j.lines(archives[len(archives)-1], 0, func(line []byte) bool {
		highest = max(highest, lineSeq(line))
		return true
	})
	return highest
}

func (j *Journal) oversize() bool {
	st, err := os.Stat(j.Path)
	return err == nil && st.Size() >= int64(j.RotateMB)*1024*1024
}

func (j *Journal) maybeRotate() error {
	if j.RotateMB > 0 && j.oversize() {
		if err := j.rotateIf(true); err != nil {
			return err
		}
	}
	if j.KeepDays > 0 {
		j.pruneArchives()
	}
	return nil
}

func (j *Journal) rotate() error { return j.rotateIf(false) }

func (j *Journal) stem() string {
	return strings.TrimSuffix(filepath.Base(j.Path), filepath.Ext(j.Path))
}

func (j *Journal) rotateIf(onlyIfOversize bool) error {
	exists := func(p string) bool { _, err := os.Lstat(p); return err == nil }
	dir := filepath.Dir(j.Path)

	release, err := journalLock(j.LockPath())
	if err != nil {
		return err
	}
	// Another process may have rotated while this one waited.
	if onlyIfOversize && !j.oversize() {
		release()
		return nil
	}
	stamp := time.Now().UTC().Format("20060102T150405")
	base := fmt.Sprintf("%s-%s", j.stem(), stamp)
	for n := 1; exists(filepath.Join(dir, base+".log")) || exists(filepath.Join(dir, base+".log.gz")); n++ {
		base = fmt.Sprintf("%s-%s_%03d", j.stem(), stamp, n)
	}
	rotated := filepath.Join(dir, base+".log")
	archive := rotated + ".gz"
	// The number to go on from is on disk before the file that says it is
	// renamed away; without it the next writer would have to open an archive.
	err = sidecar.WriteJSON(j.SeqPath(), map[string]any{"next": j.lastSeq() + 1})
	if err == nil {
		err = os.Rename(j.Path, rotated)
	}
	j.forgetCaches()
	release()
	if err != nil {
		return err
	}
	// The renamed file is opened only once this is held: a Rewrite in
	// between has then finished replacing it, and none can start.
	packed, err := journalLock(j.packLockPath())
	if err != nil {
		return err
	}
	defer packed()
	// Rename first (atomic), then compress the renamed file, with the journal
	// lock released: appends meanwhile go to a new active file, and none is
	// lost. A crash mid-compression leaves the plain rotated file behind;
	// readers still include it. Compression goes through a temp name so a
	// crash can never leave a *truncated* file under the archive name.
	src, err := os.Open(rotated)
	if err != nil {
		return err
	}
	defer src.Close()
	tmp := archive + ".tmp"
	dst, err := openPrivate(tmp, os.O_TRUNC)
	if err != nil {
		return err
	}
	gw := gzip.NewWriter(dst)
	if _, err := io.Copy(gw, src); err != nil {
		_ = gw.Close()
		_ = dst.Close()
		return err
	}
	if err := gw.Close(); err != nil {
		_ = dst.Close()
		return err
	}
	if err := dst.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp, archive); err != nil {
		return err
	}
	return os.Remove(rotated)
}

// StartAfter numbers whatever comes next above seq. A journal that came out
// of a backup would otherwise hand out numbers its readers have already seen
// for other changes.
func (j *Journal) StartAfter(seq int64) error {
	if j.lastSeq() >= seq {
		return nil
	}
	if st, err := os.Stat(j.Path); err == nil && st.Size() > 0 {
		if err := j.rotate(); err != nil {
			return err
		}
	}
	release, err := journalLock(j.LockPath())
	if err != nil {
		return err
	}
	defer release()
	return sidecar.WriteJSON(j.SeqPath(), map[string]any{"next": seq + 1})
}

func (j *Journal) pruneArchives() {
	dir := filepath.Dir(j.Path)
	cutoff := time.Now().Add(-time.Duration(j.KeepDays) * 24 * time.Hour)
	// `-*.log` covers plain rotated files orphaned by a crash before
	// compression finished, `-*.log.gz.tmp` half-written compressions.
	stem := globEscape(j.stem())
	for _, pattern := range []string{
		stem + "-*.log.gz", stem + "-*.log", stem + "-*.log.gz.tmp",
	} {
		matches, _ := filepath.Glob(filepath.Join(globEscape(dir), pattern))
		for _, p := range matches {
			st, err := os.Stat(p)
			if err == nil && st.ModTime().Before(cutoff) {
				_ = os.Remove(p)
			}
		}
	}
}

// archives lists the rotated files, oldest first.
func (j *Journal) archives() []string {
	if _, err := os.Lstat(j.compactPath()); err == nil {
		j.finishCompaction()
	}
	// Plain `-*.log` files are rotations orphaned by a crash before
	// compression finished — their entries are still valid history. When
	// both x.log and x.log.gz exist (older code could crash between
	// compressing and unlinking), the plain file wins: it is complete by
	// construction, while the archive may be truncated and would
	// double-count whatever did decompress.
	prefix := filepath.Join(globEscape(filepath.Dir(j.Path)), globEscape(j.stem()))
	files, _ := filepath.Glob(prefix + "-*.log")
	plain := make(map[string]bool, len(files))
	for _, p := range files {
		plain[p] = true
	}
	packed, _ := filepath.Glob(prefix + "-*.log.gz")
	for _, p := range packed {
		if !plain[strings.TrimSuffix(p, ".gz")] {
			files = append(files, p)
		}
	}
	key := func(p string) string {
		return strings.TrimSuffix(strings.TrimSuffix(p, ".gz"), ".log")
	}
	sort.Slice(files, func(a, b int) bool { return key(files[a]) < key(files[b]) })
	return files
}

// Files is every journal file on disk in the order written: the archives,
// oldest first, then the active file.
func (j *Journal) Files() []string {
	files := j.archives()
	if _, err := os.Stat(j.Path); err == nil {
		files = append(files, j.Path)
	}
	return files
}

// lines calls fn with each non-empty line of one journal file, from byte
// offset on (plain files only), until fn returns false.
func (j *Journal) lines(path string, offset int64, fn func(line []byte) bool) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	var r io.Reader = f
	if strings.HasSuffix(path, ".gz") {
		gr, err := gzip.NewReader(f)
		if err != nil {
			return
		}
		defer gr.Close()
		r = gr
	} else if offset > 0 {
		if _, err := f.Seek(offset, io.SeekStart); err != nil {
			return
		}
	}
	br := bufio.NewReaderSize(r, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			// A truncated archive (crash mid-compression) fails at the gzip
			// layer, not per line — it must not make the rest of history
			// unreadable. What was read of its last line is not a line.
			log.Printf("ai-houkai journal read %s: %v", path, err)
			return
		}
		if line = bytes.TrimSpace(line); len(line) > 0 && !fn(line) {
			return
		}
		if err != nil {
			return
		}
	}
}

// Scan is the one walk over the journal as it is on disk: every non-empty
// line of every file (archives first when asked for, then the active file),
// in the order written, until fn returns false. Lines are raw: numbered or
// not, readable or not, of any scope.
//
// A journal narrowed to a scope passes on only the lines it can read and that
// are the scope's.
func (j *Journal) Scan(includeArchives bool, fn func(file string, line []byte) bool) {
	if j.visible == nil {
		j.scan(includeArchives, fn)
		return
	}
	j.scan(includeArchives, func(file string, line []byte) bool {
		if e, ok := j.decode(line); !ok || !j.matches(e, ReadOpts{}) {
			return true
		}
		return fn(file, line)
	})
}

// scan is Scan of every line, for the journal's own bookkeeping.
func (j *Journal) scan(includeArchives bool, fn func(file string, line []byte) bool) {
	files := []string{j.Path}
	if includeArchives {
		files = j.Files()
	}
	for _, path := range files {
		more := true
		j.lines(path, 0, func(line []byte) bool {
			more = fn(path, line)
			return more
		})
		if !more {
			return
		}
	}
}

func (j *Journal) forgetCaches() {
	j.mu.Lock()
	j.cachedInfo, j.firstSeqs = nil, nil
	j.mu.Unlock()
}

// Rewrite passes every line on disk through change and keeps what it
// returns: the line as it was, another in its place, or nil to drop it. It
// returns how many lines came back different. A file nothing changed in is
// not touched; one that did change is replaced atomically, packed as it was
// and as old as it was (retention goes by age). Appends and rotations wait
// while this runs.
func (j *Journal) Rewrite(change func(line []byte) []byte) (int, error) {
	if err := os.MkdirAll(filepath.Dir(j.Path), 0o755); err != nil {
		return 0, err
	}
	release, err := journalLock(j.LockPath())
	if err != nil {
		return 0, err
	}
	defer release()
	packed, err := journalLock(j.packLockPath())
	if err != nil {
		return 0, err
	}
	defer packed()
	defer j.forgetCaches()
	changed := 0
	for _, path := range j.Files() {
		var kept [][]byte
		differs := 0
		j.lines(path, 0, func(line []byte) bool {
			out := change(append([]byte{}, line...))
			if out == nil || !bytes.Equal(out, line) {
				differs++
			}
			if out != nil {
				kept = append(kept, out)
			}
			return true
		})
		if differs == 0 {
			continue
		}
		if err := replaceJournalFile(path, kept); err != nil {
			return changed, err
		}
		changed += differs
	}
	return changed, nil
}

// replaceJournalFile puts lines in place of the journal file at path through
// a temporary file beside it. The caller holds the journal lock.
func replaceJournalFile(path string, lines [][]byte) error {
	tmp, err := stageJournalFile(path, lines)
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	syncDir(filepath.Dir(path))
	return nil
}

// stageJournalFile writes lines to a temporary file beside path, packed as
// path is and as old as it is (retention goes by age), and returns its name.
func stageJournalFile(path string, lines [][]byte) (string, error) {
	tmp := path + ".tmp"
	f, err := openPrivate(tmp, os.O_TRUNC)
	if err != nil {
		return "", err
	}
	var w io.Writer = f
	var gw *gzip.Writer
	if strings.HasSuffix(path, ".gz") {
		gw = gzip.NewWriter(f)
		w = gw
	}
	bw := bufio.NewWriter(w)
	for _, line := range lines {
		_, _ = bw.Write(line)
		_ = bw.WriteByte('\n')
	}
	err = bw.Flush()
	if gw != nil {
		if cerr := gw.Close(); err == nil {
			err = cerr
		}
	}
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return "", err
	}
	if st, serr := os.Stat(path); serr == nil {
		_ = os.Chtimes(tmp, st.ModTime(), st.ModTime())
	}
	return tmp, nil
}

// firstSeq is the first number in one file, 0 when it has none.
func (j *Journal) firstSeq(path string) int64 {
	// The beginning tells one active file from the next, which may well get
	// the same inode.
	f, err := os.Open(path)
	if err != nil {
		return 0
	}
	start := make([]byte, 128)
	n, _ := io.ReadFull(f, start)
	_ = f.Close()
	key := filepath.Base(path) + "\x00" + string(start[:n])
	j.mu.Lock()
	first, ok := j.firstSeqs[key]
	j.mu.Unlock()
	if ok {
		return first
	}
	j.lines(path, 0, func(line []byte) bool {
		first = lineSeq(line)
		return first == 0
	})
	if first == 0 && path == j.Path {
		return 0 // it may still get one
	}
	j.mu.Lock()
	if j.firstSeqs == nil {
		j.firstSeqs = map[string]int64{}
	}
	j.firstSeqs[key] = first
	j.mu.Unlock()
	return first
}

// Head is the highest number given out, by any store writing this journal.
func (j *Journal) Head() int64 { return j.lastSeq() }

// Oldest is the lowest number still on disk, 0 when nothing is numbered.
func (j *Journal) Oldest() int64 {
	for _, path := range j.Files() {
		if first := j.firstSeq(path); first > 0 {
			return first
		}
	}
	return 0
}

// HasUnnumberedStart says whether history on disk begins before entries were
// numbered.
func (j *Journal) HasUnnumberedStart() bool {
	unnumbered := false
	j.scan(true, func(_ string, line []byte) bool {
		unnumbered = lineSeq(line) == 0
		return false
	})
	return unnumbered
}

// offsetAfter is where in the active file the entries after seq begin.
func (j *Journal) offsetAfter(seq int64) int64 {
	if seq <= 0 {
		return 0
	}
	f, err := os.Open(j.Path)
	if err != nil {
		return 0
	}
	defer f.Close()
	offset, err := f.Seek(0, io.SeekEnd)
	if err != nil {
		return 0
	}
	found := false
	_ = linesBackward(f, func(at int64, line []byte) bool {
		if n := lineSeq(line); n > 0 && n <= seq {
			found = true
			return false
		}
		offset = at
		return true
	})
	if !found {
		return 0
	}
	return offset
}

// readFrom calls fn with the numbered entries of this scope after seq,
// oldest first, until it returns false.
//
// The active file is searched from its end, so catching up costs what is new
// and not what is stored; archives are opened only when seq is older than the
// active file.
func (j *Journal) readFrom(seq int64, includeArchives bool, fn func(JournalEntry) bool) {
	type part struct {
		path   string
		offset int64
	}
	var files []part
	if includeArchives {
		archives := j.archives()
		starts := make([]int64, len(archives)+1)
		for i, p := range archives {
			starts[i] = j.firstSeq(p)
		}
		starts[len(archives)] = j.firstSeq(j.Path)
		// An archive ends where the next numbered file starts.
		for i, p := range archives {
			var following int64
			for _, s := range starts[i+1:] {
				if s > 0 {
					following = s
					break
				}
			}
			if starts[i] > 0 && (following == 0 || seq+1 < following) {
				files = append(files, part{p, 0})
			}
		}
	}
	if _, err := os.Stat(j.Path); err == nil {
		files = append(files, part{j.Path, j.offsetAfter(seq)})
	}
	last, more := seq, true
	for _, p := range files {
		j.lines(p.path, p.offset, func(line []byte) bool {
			if lineSeq(line) <= last {
				return true
			}
			e, ok := j.decode(line)
			if !ok {
				return true
			}
			last = e.Seq
			if j.Scope != "" && e.Scope != j.Scope {
				return true
			}
			if j.visible != nil && !j.visible(e) {
				return true
			}
			more = fn(e)
			return more
		})
		if !more {
			return
		}
	}
}

// ReadFrom returns the numbered entries after seq, oldest first, at most
// limit of them (0: all).
func (j *Journal) ReadFrom(seq int64, limit int, includeArchives bool) []JournalEntry {
	out := []JournalEntry{}
	j.readFrom(seq, includeArchives, func(e JournalEntry) bool {
		out = append(out, e)
		return limit <= 0 || len(out) < limit
	})
	return out
}

// FindBySeq returns the entry with exactly this number, if it belongs to
// this scope.
func (j *Journal) FindBySeq(seq int64) *JournalEntry {
	if seq <= 0 {
		return nil
	}
	found := j.ReadFrom(seq-1, 1, true)
	if len(found) == 0 || found[0].Seq != seq {
		return nil
	}
	return &found[0]
}

// ReadOpts filters Journal.Read output.
type ReadOpts struct {
	Since           float64
	Until           float64
	Op              string
	Actor           string
	MemoryID        string
	Limit           int
	IncludeArchives bool
}

func (j *Journal) matches(e JournalEntry, opts ReadOpts) bool {
	return (j.Scope == "" || e.Scope == j.Scope) &&
		(opts.Since == 0 || e.TS >= opts.Since) &&
		(opts.Until == 0 || e.TS <= opts.Until) &&
		(opts.Op == "" || e.Op == opts.Op) &&
		(opts.Actor == "" || e.Actor == opts.Actor) &&
		(opts.MemoryID == "" || e.ID == opts.MemoryID) &&
		(j.visible == nil || j.visible(e))
}

// Read streams matching entries oldest first. Truncated or damaged lines are
// skipped: the journal is best-effort forensics, not strict consistency.
func (j *Journal) Read(opts ReadOpts) ([]JournalEntry, error) {
	var out []JournalEntry
	var failed error
	j.scan(opts.IncludeArchives, func(_ string, line []byte) bool {
		e, ok := j.decode(line)
		if !ok {
			// A sealed line is not a damaged one: say that the key is missing.
			failed = j.unopened(line)
			return failed == nil
		}
		if !j.matches(e, opts) {
			return true
		}
		out = append(out, e)
		return opts.Limit <= 0 || len(out) < opts.Limit
	})
	return out, failed
}

// Tail returns the newest n entries of the active file matching the filters,
// oldest first — the end of what Read returns, without parsing the whole
// file: it reads backwards and stops as soon as it has n.
func (j *Journal) Tail(n int, opts ReadOpts) []JournalEntry {
	found := []JournalEntry{}
	if n <= 0 {
		return found
	}
	f, err := os.Open(j.Path)
	if err != nil {
		return found
	}
	defer f.Close()
	_ = linesBackward(f, func(_ int64, line []byte) bool {
		if e, ok := j.decode(line); ok && j.matches(e, opts) {
			found = append(found, e)
		}
		return len(found) < n
	})
	for a, b := 0, len(found)-1; a < b; a, b = a+1, b-1 {
		found[a], found[b] = found[b], found[a]
	}
	return found
}

// FindByTS returns the entry whose timestamp is closest to ts within tol
// (seconds): an exact match wins, otherwise the nearest entry, the earliest on
// a tie. Batch operations (RememberMany, supersede, merge) write several
// entries microseconds apart, so "first entry inside the window" picked a
// sibling and an undo-by-ts reversed the wrong operation.
func (j *Journal) FindByTS(ts, tol float64) (*JournalEntry, error) {
	if tol <= 0 {
		tol = 1e-3
	}
	entries, err := j.Read(ReadOpts{
		Since: ts - tol, Until: ts + tol, IncludeArchives: true,
	})
	if err != nil {
		return nil, err
	}
	best, bestD := -1, math.Inf(1)
	for i, e := range entries {
		d := math.Abs(e.TS - ts)
		if d <= tol && d < bestD {
			best, bestD = i, d
			if d == 0 {
				break
			}
		}
	}
	if best < 0 {
		return nil, nil
	}
	return &entries[best], nil
}
