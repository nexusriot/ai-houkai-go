package memory

// Encryption at rest of the journal: each line keeps its number, its
// collection and its checksum in the clear, which is all that numbering,
// rotation and Verify need, and seals the rest, bound to its number.

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"

	"github.com/nexusriot/ai-houkai-go/internal/embed"
	"github.com/nexusriot/ai-houkai-go/internal/encrypt"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// sealedStart is how a sealed line begins, and no plain one does: a plain
// line may well say "enc" somewhere, in a field of its own.
var sealedStart = regexp.MustCompile(`(?m)^\{("seq":\d+,)?"scope":"[^"]*","enc":"`)

// sealedLine is what a sealed line shows in the clear.
type sealedLine struct {
	Seq   int64  `json:"seq"`
	Scope string `json:"scope"`
	Enc   string `json:"enc"`
	Op    string `json:"op"`
	CRC   string `json:"crc"`
}

// sealedParts reads a line as a sealed one; false for a plain line, even one
// that mentions "enc" somewhere in what it says.
func sealedParts(line []byte) (sealedLine, bool) {
	var rec sealedLine
	if !sealedStart.Match(line) || json.Unmarshal(line, &rec) != nil {
		return rec, false
	}
	return rec, rec.Enc != "" && rec.Op == ""
}

// sealAAD binds what a line seals to its number, so a line moved to another
// number does not open.
func sealAAD(seq int64) []byte { return fmt.Appendf(nil, "j%d", seq) }

// encodeSealed is an entry as one line (without the newline) with everything
// but its number, the collection it belongs to and the checksum sealed.
func encodeSealed(e JournalEntry, cipher *encrypt.Bound) ([]byte, error) {
	seq, scope := e.Seq, e.Scope
	e.Seq, e.Scope, e.CRC = 0, "", ""
	said, err := json.Marshal(e)
	if err != nil {
		return nil, err
	}
	quoted, err := json.Marshal(scope)
	if err != nil {
		return nil, err
	}
	var line bytes.Buffer
	line.WriteByte('{')
	if seq > 0 {
		fmt.Fprintf(&line, `"seq":%d,`, seq)
	}
	fmt.Fprintf(&line, `"scope":%s,"enc":"%s"}`, quoted, cipher.Seal(said, sealAAD(seq)))
	out := line.Bytes()
	if seq > 0 {
		sum := crc32.ChecksumIEEE(out)
		out = append(out[:len(out)-1], fmt.Sprintf(`,"crc":"%08x"}`, sum)...)
	}
	return out, nil
}

// encode is an entry as this journal writes it (without the newline).
func (j *Journal) encode(e JournalEntry) ([]byte, error) {
	if j.cipher != nil {
		return encodeSealed(e, j.cipher)
	}
	return encodeJournalEntry(e)
}

// decodeWith reads a line, opening a sealed one with cipher; false for a
// line cut short, damaged, or sealed with something else.
func decodeWith(line []byte, cipher *encrypt.Bound) (JournalEntry, bool) {
	rec, sealed := sealedParts(line)
	if !sealed {
		return decodeJournalLine(line)
	}
	if cipher == nil {
		return JournalEntry{}, false
	}
	said, ok := cipher.Open(rec.Enc, sealAAD(rec.Seq))
	if !ok {
		return JournalEntry{}, false
	}
	e, ok := decodeJournalLine(said)
	e.Seq, e.Scope, e.CRC = rec.Seq, rec.Scope, rec.CRC
	return e, ok
}

// decode is a line as this journal reads it.
func (j *Journal) decode(line []byte) (JournalEntry, bool) { return decodeWith(line, j.cipher) }

// unopened says why a line decode refused must not be taken for damage: it
// is sealed and this journal has no key. nil when damage is all it is.
func (j *Journal) unopened(line []byte) error {
	if j.cipher == nil {
		if _, sealed := sealedParts(line); sealed {
			return encrypt.KeyErrorf("the journal is encrypted and was opened without its key")
		}
	}
	return nil
}

// Cipher is what seals the lines this journal writes and opens those it
// reads; nil for a plain journal.
func (j *Journal) Cipher() *encrypt.Bound { return j.cipher }

// SetCipher makes the journal seal what it writes from now on.
func (j *Journal) SetCipher(cipher *encrypt.Bound) { j.cipher = cipher }

// Recode writes every line again as cipher would: sealed, or plain for nil.
// Lines already so are left; this journal then uses cipher. It returns how
// many lines changed.
func (j *Journal) Recode(cipher *encrypt.Bound) (int, error) {
	reading := j.cipher
	var failed error
	changed, err := j.Rewrite(func(line []byte) []byte {
		_, sealed := sealedParts(line)
		if sealed == (cipher != nil) && (cipher == nil || reading == cipher) {
			return line
		}
		e, ok := decodeWith(line, reading)
		if !ok {
			return line
		}
		var out []byte
		var err error
		if cipher != nil {
			out, err = encodeSealed(e, cipher)
		} else {
			out, err = encodeJournalEntry(e)
		}
		if err != nil {
			failed = err
			return line
		}
		return out
	})
	if err == nil {
		err = failed
	}
	if err != nil {
		return changed, err
	}
	j.cipher = cipher
	return changed, nil
}

// hasSealedLines says whether the journal at path holds encrypted lines: the
// start and the end of the active file, and the start of the newest archive,
// are looked at.
func hasSealedLines(path string) bool {
	const look = 1 << 16
	if f, err := os.Open(path); err == nil {
		head := make([]byte, look)
		n, _ := io.ReadFull(f, head)
		found := sealedStart.Match(head[:n])
		if st, err := f.Stat(); err == nil && !found && st.Size() > look {
			tail := make([]byte, look)
			n, _ := f.ReadAt(tail, st.Size()-look)
			found = sealedStart.Match(tail[:n])
		}
		_ = f.Close()
		if found {
			return true
		}
	}
	j := &Journal{journalFile: &journalFile{Path: path}}
	archives, _ := filepath.Glob(filepath.Join(globEscape(filepath.Dir(path)), globEscape(j.stem())+"-*.log.gz"))
	if len(archives) == 0 {
		return false
	}
	sort.Strings(archives)
	f, err := os.Open(archives[len(archives)-1])
	if err != nil {
		return false
	}
	defer f.Close()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return false
	}
	head := make([]byte, look)
	n, _ := io.ReadFull(zr, head)
	return sealedStart.Match(head[:n])
}

// journalPathOf is where the journal of a store with this configuration is.
func journalPathOf(cfg StoreConfig) string {
	if cfg.JournalPath != "" {
		return cfg.JournalPath
	}
	// Default sits next to the store directory.
	return filepath.Join(filepath.Dir(cfg.Path), "journal.log")
}

// openCipher is the cipher of the journal a store with this configuration
// keeps, checked against the key record beside it; nil without a key. With
// create false nothing is written.
func openCipher(cfg StoreConfig, create bool) (*encrypt.Cipher, *encrypt.Bound, error) {
	path := journalPathOf(cfg)
	dir := filepath.Dir(path)
	if _, err := os.Stat(encrypt.KeycheckPath(dir)); err != nil && hasSealedLines(path) {
		return nil, nil, encrypt.Errorf("the journal in %s is encrypted and its key record, %s, "+
			"is missing: put that file back from a backup", dir, encrypt.Keycheck)
	}
	return encrypt.OpenStoreCipher(dir, cfg.EncryptionKey, create)
}

// CheckEncryption says why a store with this configuration cannot be opened:
// its journal is encrypted and the key is missing or another, or the key
// record is. It writes nothing, so a binary can ask before it opens anything.
func CheckEncryption(cfg StoreConfig) error {
	_, _, err := openCipher(cfg, false)
	return err
}

// OpenMemoryStore creates a store as NewMemoryStore does, for a caller that
// can be told no: with EncryptionKey set the journal is kept encrypted, and
// one that already is cannot be opened without the key it was encrypted
// with. The error matches encrypt.ErrEncryption, and nothing was written.
func OpenMemoryStore(backend vector.Backend, embedder embed.Embedder, cfg StoreConfig) (*MemoryStore, error) {
	if err := cfg.Scope.Validate(); err != nil {
		return nil, err
	}
	cipher, bound, err := openCipher(cfg, !cfg.ReadOnly)
	if err != nil {
		return nil, err
	}
	s := newMemoryStore(backend, embedder, cfg)
	s.cipher = cipher
	if s.journal != nil {
		s.journal.cipher = bound
	}
	// With the key in place: the check reads the journal.
	s.linksCheckOnOpen()
	return s, nil
}

// EncryptJournal writes every journal line again with this store's key, so
// that what was written before the key was set is sealed too; it returns how
// many changed. With decrypt, the reverse: plain lines, and the store no
// longer asks for a key.
func (s *MemoryStore) EncryptJournal(ctx context.Context, decrypt bool) (int, error) {
	if err := s.refuseWithinScope("encrypt_journal"); err != nil {
		return 0, err
	}
	if err := s.refuseIfReadOnly(); err != nil {
		return 0, err
	}
	if s.cipher == nil {
		return 0, encrypt.KeyErrorf("this store was opened without an encryption key")
	}
	// Every line is written again: writers wait, as for a compaction.
	changed := 0
	err := s.WithExclusiveWrites(ctx, WholeStoreLockTimeout, func(context.Context) (err error) {
		changed, err = s.encryptJournal(decrypt)
		return err
	})
	return changed, err
}

// encryptJournal is the whole of it; whatever has to keep other writers out
// for its length wraps this one call.
func (s *MemoryStore) encryptJournal(decrypt bool) (int, error) {
	if !decrypt {
		if s.journal == nil {
			return 0, nil
		}
		return s.journal.Recode(s.journal.cipher)
	}
	changed := 0
	if s.journal != nil {
		var err error
		if changed, err = s.journal.Recode(nil); err != nil {
			return changed, err
		}
	}
	if err := os.Remove(encrypt.KeycheckPath(filepath.Dir(journalPathOf(s.cfg)))); err != nil && !os.IsNotExist(err) {
		return changed, err
	}
	s.cipher = nil
	return changed, nil
}
