package memory

// Optional encryption at rest: the journal and exported archives.

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/encrypt"
)

const encSecret = "ZEBRAQUARTZ lives behind the sealed door"

var encKey = encrypt.GenerateKey()

func withKey(key string) func(*StoreConfig) {
	return func(c *StoreConfig) { c.EncryptionKey = key }
}

// encJournalBytes is every journal file under root/db, unpacked.
func encJournalBytes(t *testing.T, root string) []byte {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(root, "db", "journal*"))
	var out []byte
	for _, path := range files {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(path, ".gz") {
			zr, err := gzip.NewReader(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			if data, err = io.ReadAll(zr); err != nil {
				t.Fatal(err)
			}
		}
		out = append(out, data...)
	}
	return out
}

// encSnapshot is every file under dir but the vector store, by name.
func encSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			if d != nil && d.IsDir() && d.Name() == "chroma" {
				return filepath.SkipDir
			}
			return err
		}
		data, err := os.ReadFile(path)
		files[path] = string(data)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func encTexts(entries []JournalEntry) []string {
	texts := []string{}
	for _, e := range entries {
		text, _ := e.After["text"].(string)
		texts = append(texts, text)
	}
	return texts
}

// The journal

func TestWhatIsWrittenCannotBeReadOffTheDisk(t *testing.T) {
	root := t.TempDir()
	s := cjOpen(t, root, "test", withKey(encKey))
	m, _, _, err := s.Remember(context.Background(), encSecret, RememberOpts{Tags: []string{"sealedtag"}})
	if err != nil {
		t.Fatal(err)
	}
	cjEdit(t, s, m.ID, encSecret+", twice")
	raw := encJournalBytes(t, root)
	for _, plain := range []string{"ZEBRAQUARTZ", "sealedtag", m.ID, `"op"`} {
		if bytes.Contains(raw, []byte(plain)) {
			t.Errorf("%s can be read off the journal", plain)
		}
	}
	if !bytes.Contains(raw, []byte(`"enc":"`)) {
		t.Fatalf("%s", raw)
	}
}

func TestASealedJournalReadsBackAsUsual(t *testing.T) {
	ctx := context.Background()
	s := cjOpen(t, t.TempDir(), "test", withKey(encKey))
	m := feedRemember(t, s, encSecret)
	cjEdit(t, s, m.ID, "changed")
	entries := readAll(t, s.Journal())
	if !reflect.DeepEqual(cjOps(entries), []string{"remember", "edit"}) ||
		entries[0].After["text"] != encSecret || entries[0].Seq != 1 || entries[0].Scope != s.Journal().Scope {
		t.Fatalf("%+v", entries)
	}
	if report := s.Journal().Verify(); !report.OK {
		t.Fatalf("%+v", report)
	}
	if ops := cjOps(fkMust[[]JournalEntry](t)(s.History(ctx, m.ID, true))); !reflect.DeepEqual(ops, []string{"remember", "edit"}) {
		t.Fatal(ops)
	}
	if then := fkMust[*Memory](t)(s.GetAt(ctx, m.ID, entries[0].TS)); then == nil || then.Text != encSecret {
		t.Fatalf("%+v", then)
	}
	if page := feedChanges(t, s, 0, 500, ""); page.Changes[0].ID != m.ID {
		t.Fatalf("%+v", page)
	}
	if found := s.Journal().FindBySeq(2); found == nil || found.Op != "edit" {
		t.Fatalf("%+v", found)
	}
	cjOK(t)(s.Undo(ctx, entries[1]))
	if now := fkMust[Memory](t)(s.GetByID(ctx, m.ID)); now.Text != encSecret {
		t.Fatal(now.Text)
	}
	if last := s.Journal().Tail(1, ReadOpts{}); len(last) != 1 || last[0].Op != "undo" {
		t.Fatalf("%+v", last)
	}
}

func TestRotatedArchivesStaySealedAndReadable(t *testing.T) {
	root := t.TempDir()
	s := cjOpen(t, root, "test", withKey(encKey))
	feedRemember(t, s, encSecret)
	if err := s.Journal().rotate(); err != nil {
		t.Fatal(err)
	}
	feedRemember(t, s, "after the rotation")
	if bytes.Contains(encJournalBytes(t, root), []byte("ZEBRAQUARTZ")) {
		t.Fatal("the archive is readable")
	}
	if len(readAll(t, s.Journal())) != 2 || !s.Journal().Verify().OK {
		t.Fatalf("%+v", s.Journal().Verify())
	}
}

func TestTheNextOpeningNeedsTheSameKey(t *testing.T) {
	root := t.TempDir()
	cjOpen(t, root, "test", withKey(encKey))
	feedRemember(t, cjOpen(t, root, "test", withKey(encKey)), "still the right key")
}

func TestAWrongOrMissingKeyFailsClearlyAndWritesNothing(t *testing.T) {
	for wrong, says := range map[string]string{"": "no key was given", "another key entirely": "does not match"} {
		root := t.TempDir()
		feedRemember(t, cjOpen(t, root, "test", withKey(encKey)), encSecret)
		before := encSnapshot(t, filepath.Join(root, "db"))
		for what, err := range map[string]error{
			"opening":  func() error { _, err := cjTryOpen(t, root, "test", withKey(wrong)); return err }(),
			"checking": CheckEncryption(StoreConfig{Path: filepath.Join(root, "db", "chroma"), EncryptionKey: wrong}),
		} {
			if !errors.Is(err, encrypt.ErrKey) || !strings.Contains(err.Error(), says) {
				t.Errorf("%s with %q: %v", what, wrong, err)
			}
		}
		if after := encSnapshot(t, filepath.Join(root, "db")); !reflect.DeepEqual(after, before) {
			t.Errorf("%q: something was written", wrong)
		}
	}
}

// NewMemoryStore has no error to return.
func TestTheOldConstructorPanicsOnAWrongKey(t *testing.T) {
	root := t.TempDir()
	cjOpen(t, root, "test", withKey(encKey))
	defer func() {
		if said := fmt.Sprint(recover()); !strings.Contains(said, "no key was given") {
			t.Fatal(said)
		}
	}()
	path := filepath.Join(root, "db", "chroma")
	NewMemoryStore(nil, &stubEmbedder{dim: 16}, DefaultStoreConfig(path, "test"))
}

func TestTheKeyRecordHoldsNoKey(t *testing.T) {
	root := t.TempDir()
	cjOpen(t, root, "test", withKey(encKey))
	record := fkMust[[]byte](t)(os.ReadFile(filepath.Join(root, "db", encrypt.Keycheck)))
	if bytes.Contains(record, []byte(encKey)) || !bytes.Contains(record, []byte("AES-256-GCM")) {
		t.Fatalf("%s", record)
	}
}

func TestADamagedKeyRecordIsAnErrorNotAGuess(t *testing.T) {
	root := t.TempDir()
	cjOpen(t, root, "test", withKey(encKey))
	if err := os.WriteFile(filepath.Join(root, "db", encrypt.Keycheck), []byte(`{"v": 1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := cjTryOpen(t, root, "test", withKey(encKey)); !errors.Is(err, encrypt.ErrEncryption) ||
		!strings.Contains(err.Error(), "not a usable key record") {
		t.Fatal(err)
	}
}

func TestALostKeyRecordIsNotReplaced(t *testing.T) {
	root := t.TempDir()
	feedRemember(t, cjOpen(t, root, "test", withKey(encKey)), encSecret)
	if err := os.Remove(filepath.Join(root, "db", encrypt.Keycheck)); err != nil {
		t.Fatal(err)
	}
	before := encSnapshot(t, filepath.Join(root, "db"))
	for _, key := range []string{encKey, ""} {
		_, err := cjTryOpen(t, root, "test", withKey(key))
		if !errors.Is(err, encrypt.ErrEncryption) || !strings.Contains(err.Error(), "key record, keycheck.json, is missing") {
			t.Errorf("%q: %v", key, err)
		}
	}
	if after := encSnapshot(t, filepath.Join(root, "db")); !reflect.DeepEqual(after, before) {
		t.Error("something was written")
	}
}

func TestAReadOnlyOpeningDoesNotStartEncrypting(t *testing.T) {
	root := t.TempDir()
	cjOpen(t, root, "test", nil)
	cjOpen(t, root, "test", func(c *StoreConfig) { c.EncryptionKey, c.ReadOnly = encKey, true })
	if _, err := os.Stat(filepath.Join(root, "db", encrypt.Keycheck)); err == nil {
		t.Fatal("a key record was written")
	}
}

func TestNoKeyNoChange(t *testing.T) {
	root := t.TempDir()
	s := cjOpen(t, root, "test", nil)
	feedRemember(t, s, encSecret)
	if !bytes.Contains(encJournalBytes(t, root), []byte("ZEBRAQUARTZ")) || s.Journal().Cipher() != nil {
		t.Fatal("a store without a key sealed its journal")
	}
	if _, err := os.Stat(filepath.Join(root, "db", encrypt.Keycheck)); err == nil {
		t.Fatal("a key record was written")
	}
}

func TestLinesWrittenBeforeTheKeyStayReadable(t *testing.T) {
	root := t.TempDir()
	feedRemember(t, cjOpen(t, root, "test", nil), encSecret)
	s := cjOpen(t, root, "test", withKey(encKey))
	feedRemember(t, s, "written with the key")
	if texts := encTexts(readAll(t, s.Journal())); !reflect.DeepEqual(texts, []string{encSecret, "written with the key"}) {
		t.Fatal(texts)
	}
	if !s.Journal().Verify().OK || !bytes.Contains(encJournalBytes(t, root), []byte("ZEBRAQUARTZ")) {
		t.Fatalf("%+v", s.Journal().Verify())
	}
}

func TestEncryptJournalSealsTheOlderLines(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	plain := cjOpen(t, root, "test", nil)
	old := feedRemember(t, plain, encSecret)
	if err := plain.Journal().rotate(); err != nil {
		t.Fatal(err)
	}
	// A plain line that carries an "enc" of its own is sealed like any other.
	if _, _, _, err := plain.Remember(ctx, encSecret+" again", RememberOpts{Source: `"enc":"`}); err != nil {
		t.Fatal(err)
	}
	plain.journalEntry("export", "", nil, nil, map[string]any{"enc": "ZEBRAQUARTZ in a field called enc"})
	s := cjOpen(t, root, "test", withKey(encKey))
	if changed, err := s.EncryptJournal(ctx, false); changed != 3 || err != nil {
		t.Fatal(changed, err)
	}
	if bytes.Contains(encJournalBytes(t, root), []byte("ZEBRAQUARTZ")) {
		t.Fatal("an older line is still readable")
	}
	if again, err := s.EncryptJournal(ctx, false); again != 0 || err != nil || !s.Journal().Verify().OK {
		t.Fatal(again, err, s.Journal().Verify())
	}
	if then := fkMust[*Memory](t)(s.GetAt(ctx, old.ID, nowFloat())); then == nil || then.Text != encSecret {
		t.Fatalf("%+v", then)
	}
}

func TestDecryptingTurnsItOff(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := cjOpen(t, root, "test", withKey(encKey))
	feedRemember(t, s, encSecret)
	if changed, err := s.EncryptJournal(ctx, true); changed != 1 || err != nil {
		t.Fatal(changed, err)
	}
	feedRemember(t, s, "plain again")
	raw := encJournalBytes(t, root)
	if !bytes.Contains(raw, []byte("ZEBRAQUARTZ")) || bytes.Contains(raw, []byte(`"enc"`)) || !s.Journal().Verify().OK {
		t.Fatalf("%s", raw)
	}
	if _, err := os.Stat(filepath.Join(root, "db", encrypt.Keycheck)); err == nil {
		t.Fatal("the key record is still there")
	}
	if entries := readAll(t, cjOpen(t, root, "test", nil).Journal()); len(entries) != 2 {
		t.Fatalf("%+v", entries)
	}
	// What it exports from now on is plain as well.
	out := filepath.Join(root, "out.ahkai")
	if summary := fkMust[ExportSummary](t)(s.Export(ctx, out, ExportOpts{})); summary.Encrypted || encrypt.IsEncryptedArchive(out) {
		t.Fatal("a store that gave up its key still seals")
	}
}

func TestEncryptJournalNeedsAKeyAndTheWholeStore(t *testing.T) {
	ctx := context.Background()
	if _, err := cjOpen(t, t.TempDir(), "test", nil).EncryptJournal(ctx, false); !errors.Is(err, encrypt.ErrKey) ||
		!strings.Contains(err.Error(), "without an encryption key") {
		t.Fatal(err)
	}
	root := t.TempDir()
	scoped := cjOpen(t, root, "test", func(c *StoreConfig) { c.EncryptionKey, c.Scope = encKey, Scope{OwnerID: "alice"} })
	if _, err := scoped.EncryptJournal(ctx, false); !errors.Is(err, ErrScope) {
		t.Fatal(err)
	}
	ro := cjOpen(t, root, "test", func(c *StoreConfig) { c.EncryptionKey, c.ReadOnly = encKey, true })
	if _, err := ro.EncryptJournal(ctx, false); !errors.Is(err, ErrReadOnly) {
		t.Fatal(err)
	}
}

func TestAJournalReadWithoutItsKeySaysSo(t *testing.T) {
	root := t.TempDir()
	feedRemember(t, cjOpen(t, root, "test", withKey(encKey)), encSecret)
	bare := NewJournal(filepath.Join(root, "db", "journal.log"), 64, 90)
	if _, err := bare.Read(ReadOpts{}); !errors.Is(err, encrypt.ErrKey) || !strings.Contains(err.Error(), "without its key") {
		t.Fatal(err)
	}
	// Numbers are not sealed.
	if bare.Head() != 1 {
		t.Fatal(bare.Head())
	}
	// Nor is a sealed line folded away as a damaged one.
	if err := bare.rotate(); err != nil {
		t.Fatal(err)
	}
	if _, err := bare.Compact(nowFloat()+1, replay); !errors.Is(err, encrypt.ErrKey) {
		t.Fatal(err)
	}
	if kept := fkMust[[]JournalEntry](t)(cjOpen(t, root, "test", withKey(encKey)).Journal().Read(ReadOpts{IncludeArchives: true})); len(kept) != 1 {
		t.Fatalf("%+v", kept)
	}
}

func encBareJournal(t *testing.T, dir, scope string) *Journal {
	t.Helper()
	_, bound, err := encrypt.OpenStoreCipher(dir, encKey, true)
	if err != nil {
		t.Fatal(err)
	}
	j := NewJournal(filepath.Join(dir, "journal.log"), 64, 90)
	j.Scope = scope
	j.SetCipher(bound)
	return j
}

func TestALineMovedToAnotherNumberDoesNotOpen(t *testing.T) {
	j := encBareJournal(t, t.TempDir(), "")
	j.Append(JournalEntry{TS: 1, Op: "remember", Actor: "t", ID: "a", After: map[string]any{"text": "one"}})
	line := fkMust[[]byte](t)(os.ReadFile(j.Path))
	if err := os.WriteFile(j.Path, bytes.Replace(line, []byte(`{"seq":1,`), []byte(`{"seq":2,`), 1), 0o600); err != nil {
		t.Fatal(err)
	}
	j.forgetCaches()
	if entries := readAll(t, j); len(entries) != 0 || j.Verify().OK {
		t.Fatalf("%+v", entries)
	}
}

// What a store that moved does to its lines: the scope is in the clear, so
// it can be replaced, with the checksum, without the key.
func TestASealedLineSurvivesAMoveOfTheStore(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	j := encBareJournal(t, t.TempDir(), a)
	j.Append(JournalEntry{TS: 1, Op: "remember", Actor: "t", ID: "a", After: map[string]any{"text": "one"}})
	bare := NewJournal(j.Path, 64, 90)
	changed, err := bare.Rewrite(func(line []byte) []byte {
		line = bytes.Replace(line, []byte(a), []byte(b), 1)
		at := bytes.LastIndex(line, crcMark)
		body := append(append([]byte{}, line[:at]...), '}')
		return append(line[:at], fmt.Sprintf(`,"crc":"%08x"}`, crc32Of(body))...)
	})
	if changed != 1 || err != nil {
		t.Fatal(changed, err)
	}
	there := encBareJournal(t, filepath.Dir(j.Path), b)
	if entries := readAll(t, there); len(entries) != 1 || entries[0].After["text"] != "one" || !there.Verify().OK {
		t.Fatalf("%+v %+v", entries, there.Verify())
	}
}

func TestTwoCollectionsShareTheKey(t *testing.T) {
	root := t.TempDir()
	a := cjOpen(t, root, "test", withKey(encKey))
	b := cjOpen(t, root, "other", withKey(encKey))
	feedRemember(t, a, "in the first")
	feedRemember(t, b, "in the second")
	if texts := encTexts(readAll(t, b.Journal())); !reflect.DeepEqual(texts, []string{"in the second"}) {
		t.Fatal(texts)
	}
	if !a.Journal().Verify().OK {
		t.Fatalf("%+v", a.Journal().Verify())
	}
}

func TestCompactAnEncryptedJournal(t *testing.T) {
	s := cjOpen(t, t.TempDir(), "test", withKey(encKey))
	moments, _, _ := cjBusy(t, s)
	before := cjPictures(t, s, moments)
	cjCompact(t, s, moments[0])
	if !s.Journal().Verify().OK || !reflect.DeepEqual(cjPictures(t, s, moments), before) {
		t.Fatalf("%+v", s.Journal().Verify())
	}
	if bytes.Contains(cjGunzip(t, cjArchives(t, s.Journal())[0]), []byte("version of the plan")) {
		t.Fatal("the snapshots are readable")
	}
}

// Lines, a key record and an archive written by the Python port, with a
// generated key and with a passphrase: either port reads what the other wrote.
func TestWhatThePythonPortSealedOpensHere(t *testing.T) {
	for name, secret := range map[string]string{
		"key":        "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff",
		"passphrase": "correct horse battery staple",
	} {
		dir := filepath.Join("testdata", "sealed", name)
		cipher, bound, err := encrypt.OpenStoreCipher(dir, secret, false)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		j := NewJournal(filepath.Join(dir, "journal.log"), 64, 90)
		j.SetCipher(bound)
		entries := readAll(t, j)
		if len(entries) != 1 || entries[0].Seq != 7 || entries[0].Op != "remember" || entries[0].Actor != "py" ||
			entries[0].After["text"] != "sealed by the Python port" || entries[0].Scope != strings.Repeat("c", 64) {
			t.Fatalf("%s: %+v", name, entries)
		}
		if report := j.Verify(); len(report.Files) != 1 || len(report.Files[0].BadCRC) != 0 || report.Files[0].Unreadable != 0 {
			t.Fatalf("%s: %+v", name, report)
		}
		archive := fkMust[*os.File](t)(os.Open(filepath.Join(dir, "archive.bin")))
		var plain bytes.Buffer
		err = cipher.DecryptFile(archive, &plain, "archive")
		_ = archive.Close()
		if err != nil || plain.String() != "archive written by the Python port\n" {
			t.Fatalf("%s: %q %v", name, plain.String(), err)
		}
		if _, _, err := encrypt.OpenStoreCipher(dir, secret+"x", false); !errors.Is(err, encrypt.ErrKey) {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// Archives

func encExport(t *testing.T, s *MemoryStore, path string, opts ExportOpts) ExportSummary {
	t.Helper()
	return fkMust[ExportSummary](t)(s.Export(context.Background(), path, opts))
}

func TestAnExportFromAKeyedStoreIsSealed(t *testing.T) {
	root := t.TempDir()
	s := cjOpen(t, root, "test", withKey(encKey))
	feedRemember(t, s, encSecret)
	out := filepath.Join(root, "out.ahkai")
	summary := encExport(t, s, out, ExportOpts{IncludeVectors: true})
	raw := fkMust[[]byte](t)(os.ReadFile(out))
	if !summary.Encrypted || !bytes.HasPrefix(raw, []byte(encrypt.ArchiveMagic)) || !encrypt.IsEncryptedArchive(out) ||
		bytes.Contains(raw, []byte("ZEBRAQUARTZ")) {
		t.Fatalf("%+v", summary)
	}
	if _, err := gzip.NewReader(bytes.NewReader(raw)); err == nil {
		t.Fatal("the archive is plain gzip")
	}
	if last := s.Journal().Tail(1, ReadOpts{}); last[0].Op != "export" || last[0].Meta["encrypted"] != true {
		t.Fatalf("%+v", last)
	}
	if _, _, err := PeekExportHeader(out); !errors.Is(err, encrypt.ErrEncryption) {
		t.Fatal(err)
	}
	// Nothing of the archive is left beside it.
	if left := cjListing(t, root); !reflect.DeepEqual(left, []string{"db", "out.ahkai"}) {
		t.Fatal(left)
	}
}

func TestASealedArchiveImportsIntoAStoreWithTheKey(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := cjOpen(t, root, "test", withKey(encKey))
	feedRemember(t, s, encSecret)
	feedRemember(t, s, "a second memory")
	out := filepath.Join(root, "out.ahkai")
	encExport(t, s, out, ExportOpts{IncludeVectors: true})
	other := cjOpen(t, filepath.Join(root, "other"), "test", withKey(encKey))
	summary := fkMust[ImportSummary](t)(other.Import(ctx, out, ImportOpts{}))
	if summary.Imported != 2 || len(summary.Errors) != 0 {
		t.Fatalf("%+v", summary)
	}
	texts := map[string]bool{}
	for _, m := range fkMust[[]Memory](t)(other.ListRecent(ctx, 10, false, false)) {
		texts[m.Text] = true
	}
	if !texts[encSecret] || !texts["a second memory"] || len(texts) != 2 {
		t.Fatal(texts)
	}
}

func TestAnImportWithAWrongKeyFailsClearlyAndWritesNothing(t *testing.T) {
	ctx := context.Background()
	for openedWith, says := range map[string]string{"": "this archive is encrypted", "another key": "does not open this archive"} {
		root := t.TempDir()
		s := cjOpen(t, root, "test", withKey(encKey))
		feedRemember(t, s, encSecret)
		out := filepath.Join(root, "out.ahkai")
		encExport(t, s, out, ExportOpts{})
		other := cjOpen(t, filepath.Join(root, "other"), "test", withKey(openedWith))
		feedRemember(t, other, "what was here before")
		before := encSnapshot(t, filepath.Join(root, "other"))
		if _, err := other.Import(ctx, out, ImportOpts{}); !errors.Is(err, encrypt.ErrKey) || !strings.Contains(err.Error(), says) {
			t.Errorf("%q: %v", openedWith, err)
		}
		if n := fkMust[int](t)(other.Count(ctx)); n != 1 || !reflect.DeepEqual(encSnapshot(t, filepath.Join(root, "other")), before) {
			t.Errorf("%q: something was written", openedWith)
		}
	}
}

func TestAKeyCanBeGivenForOneImport(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := cjOpen(t, root, "test", withKey(encKey))
	feedRemember(t, s, encSecret)
	out := filepath.Join(root, "out.ahkai")
	encExport(t, s, out, ExportOpts{})
	plain := cjOpen(t, filepath.Join(root, "other"), "test", nil)
	if summary := fkMust[ImportSummary](t)(plain.Import(ctx, out, ImportOpts{Key: encKey})); summary.Imported != 1 {
		t.Fatalf("%+v", summary)
	}
	if _, err := plain.Import(ctx, out, ImportOpts{Key: encrypt.GenerateKey(), OnConflict: ImportOverwrite}); !errors.Is(err, encrypt.ErrKey) {
		t.Fatal(err)
	}
}

func TestACutArchiveImportsNothing(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := cjOpen(t, root, "test", withKey(encKey))
	for i := 0; i < 20; i++ {
		feedRemember(t, s, fmt.Sprintf("%s %d", encSecret, i))
	}
	out, cut := filepath.Join(root, "out.ahkai"), filepath.Join(root, "cut.ahkai")
	encExport(t, s, out, ExportOpts{})
	raw := fkMust[[]byte](t)(os.ReadFile(out))
	if err := os.WriteFile(cut, raw[:len(raw)-20], 0o600); err != nil {
		t.Fatal(err)
	}
	fkMust[int](t)(s.Nuke(ctx))
	_, err := s.Import(ctx, cut, ImportOpts{})
	if !errors.Is(err, encrypt.ErrEncryption) || !(strings.Contains(err.Error(), "cut short") || strings.Contains(err.Error(), "damaged")) {
		t.Fatal(err)
	}
	if n := fkMust[int](t)(s.Count(ctx)); n != 0 {
		t.Fatal(n)
	}
}

func TestAPlainExportOnRequest(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := cjOpen(t, root, "test", withKey(encKey))
	feedRemember(t, s, encSecret)
	out := filepath.Join(root, "plain.ahkai")
	if summary := encExport(t, s, out, ExportOpts{Encrypt: new(bool)}); summary.Encrypted {
		t.Fatalf("%+v", summary)
	}
	if !bytes.Contains(cjGunzip(t, out), []byte("ZEBRAQUARTZ")) {
		t.Fatal("not plain")
	}
	if _, sealed := s.Journal().Tail(1, ReadOpts{})[0].Meta["encrypted"]; sealed {
		t.Fatal("the journal calls it encrypted")
	}
	fkMust[int](t)(s.Nuke(ctx))
	if summary := fkMust[ImportSummary](t)(s.Import(ctx, out, ImportOpts{})); summary.Imported != 1 {
		t.Fatalf("%+v", summary)
	}
}

func TestSealingAnExportNeedsAKey(t *testing.T) {
	root := t.TempDir()
	s := cjOpen(t, root, "test", nil)
	feedRemember(t, s, encSecret)
	out, yes := filepath.Join(root, "out.ahkai"), true
	if _, err := s.Export(context.Background(), out, ExportOpts{Encrypt: &yes}); !errors.Is(err, encrypt.ErrKey) ||
		!strings.Contains(err.Error(), "needs a store opened with") {
		t.Fatal(err)
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("a file was written")
	}
	if encExport(t, s, out, ExportOpts{}).Encrypted {
		t.Fatal("sealed without a key")
	}
}

func TestADryRunReadsASealedArchive(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := cjOpen(t, root, "test", withKey(encKey))
	feedRemember(t, s, encSecret)
	out := filepath.Join(root, "out.ahkai")
	encExport(t, s, out, ExportOpts{})
	fkMust[int](t)(s.Nuke(ctx))
	if summary := fkMust[ImportSummary](t)(s.Import(ctx, out, ImportOpts{DryRun: true})); summary.Imported != 1 {
		t.Fatalf("%+v", summary)
	}
	if n := fkMust[int](t)(s.Count(ctx)); n != 0 {
		t.Fatal(n)
	}
}

func TestARebuildWorksWithAKey(t *testing.T) {
	ctx := context.Background()
	s := cjOpen(t, t.TempDir(), "test", withKey(encKey))
	feedRemember(t, s, encSecret)
	if n, err := s.RebuildVectors(ctx); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	if n := fkMust[int](t)(s.Count(ctx)); n != 1 {
		t.Fatal(n)
	}
}

// The scheme covers the journal and exported archives. With a key set, no
// file of either holds a memory's text; the vector store, which it does not
// cover, does.
func TestNoPlaintextInWhatEncryptionCovers(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := cjOpen(t, root, "test", func(c *StoreConfig) {
		c.EncryptionKey, c.AutoEntities = encKey, true
		c.FeedbackLogQueries, c.ImplicitFeedback, c.Corecall = true, true, true
	})
	m, _, _, err := s.Remember(ctx, encSecret, RememberOpts{Tags: []string{"sealedtag"}, Source: "sealedsource"})
	if err != nil {
		t.Fatal(err)
	}
	// Entries written by what came after the scheme: feedback with its
	// question, drawn feedback, a gap opened and closed, rows of a scope and
	// the tombstones of its erasure, a backup, and what a full store evicts.
	fkMust[[]Memory](t)(s.Feedback(ctx, []string{m.ID}, FeedbackHelpful, FeedbackOpts{Query: "where does ZEBRAQUARTZ live"}))
	s.NoteRecall(ctx, "ZEBRAQUARTZ whereabouts", []string{m.ID}, false, true)
	if n, err := s.NoteUse(ctx, []string{m.ID}, "opened"); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	gap, _, err := s.GapOpen(ctx, "who else knows of ZEBRAQUARTZ", []string{"sealedtag"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	fkMust[Memory](t)(s.GapResolve(ctx, gap.ID, m.ID))
	alice := fkMust[*MemoryStore](t)(s.Scoped(Scope{OwnerID: "alice"}))
	hers := feedRemember(t, alice, "ZEBRAQUARTZ as alice knows it")
	if err := alice.Link(ctx, hers.ID, feedRemember(t, alice, "ZEBRAQUARTZ, her second").ID, "related"); err != nil {
		t.Fatal(err)
	}
	fkMust[BackupSummary](t)(s.Backup(ctx, filepath.Join(root, "backups"), BackupOpts{Label: "sealed"}))
	if receipt := fkMust[map[string]any](t)(s.EraseScope(ctx, Scope{OwnerID: "alice"}, EraseOpts{Apply: true})); receipt["applied"] != true {
		t.Fatalf("%v", receipt)
	}
	full := cjOpen(t, root, "small", func(c *StoreConfig) {
		c.EncryptionKey, c.MaxMemories, c.QuotaPolicy, c.QuotaHeadroom = encKey, 2, "lru", 1
	})
	for i := 0; i < 4; i++ {
		feedRemember(t, full, fmt.Sprintf("ZEBRAQUARTZ crowded out %d", i))
	}
	ops := map[string]bool{}
	for _, e := range s.Journal().Tail(1000, ReadOpts{}) {
		ops[e.Op] = true
	}
	for _, e := range full.Journal().Tail(1000, ReadOpts{}) {
		ops["by quota"] = ops["by quota"] || e.Actor == "quota"
	}
	for _, op := range []string{"feedback", "supersede", "erased", "erase", "backup", "by quota"} {
		if !ops[op] {
			t.Errorf("no %q entry was journaled: the search below does not cover it (have %v)", op, ops)
		}
	}
	cjEdit(t, s, m.ID, encSecret+", edited")
	other := feedRemember(t, s, "ZEBRAQUARTZ once more")
	if err := s.Link(ctx, m.ID, other.ID, "related"); err != nil {
		t.Fatal(err)
	}
	cjOK(t)(s.Forget(ctx, other.ID))
	cjOK(t)(s.Undo(ctx, s.Journal().Tail(1, ReadOpts{})[0]))
	fkMust[FactResult](t)(s.FactAssert(ctx, "ZEBRAQUARTZ", "lives", "behind the door", FactOpts{}))
	if err := s.Journal().rotate(); err != nil {
		t.Fatal(err)
	}
	feedRemember(t, s, "ZEBRAQUARTZ after the rotation")
	cjCompact(t, s, nowFloat()+1)
	feedRemember(t, s, "ZEBRAQUARTZ after the compaction")
	encExport(t, s, filepath.Join(root, "exports", "out.ahkai"), ExportOpts{IncludeVectors: true})

	covered, vectors, backedUp := 0, false, false
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, _ := filepath.Rel(root, path)
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if zr, zerr := gzip.NewReader(bytes.NewReader(data)); zerr == nil {
			plain, _ := io.ReadAll(zr)
			data = append(data, plain...)
		}
		held := bytes.Contains(data, []byte("ZEBRAQUARTZ")) || bytes.Contains(data, []byte("sealedtag")) ||
			bytes.Contains(data, []byte(m.ID))
		switch {
		case strings.HasPrefix(rel, filepath.Join("db", "journal")) && !strings.HasSuffix(rel, ".lock") &&
			!strings.HasSuffix(rel, ".seq"), strings.HasPrefix(rel, "exports"),
			// The journal as a backup holds it. Its collections are the
			// exporter's plain output, which the scheme does not cover.
			strings.HasPrefix(rel, "backups") && strings.Contains(rel, filepath.Join("sidecars", "journal")):
			covered++
			backedUp = backedUp || strings.HasPrefix(rel, "backups")
			if held {
				t.Errorf("%s holds a memory in the clear", rel)
			}
		case strings.HasPrefix(rel, filepath.Join("db", "chroma")):
			vectors = vectors || held
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if covered < 3 || !backedUp {
		t.Fatalf("only %d files were looked at (the backup's journal: %v)", covered, backedUp)
	}
	if !vectors {
		t.Error("the vector store is not covered, and still its files hold no text: the search does not reach them")
	}
}

// The control: without a key the same search finds the text in the journal.
func TestTheSearchFindsPlaintextWithoutAKey(t *testing.T) {
	root := t.TempDir()
	feedRemember(t, cjOpen(t, root, "test", nil), encSecret)
	if !bytes.Contains(encJournalBytes(t, root), []byte("ZEBRAQUARTZ")) {
		t.Fatal("the journal of a store without a key does not hold the text")
	}
}

func crc32Of(b []byte) uint32 { return crc32.ChecksumIEEE(b) }
