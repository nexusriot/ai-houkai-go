package memory

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

const (
	pvEmail  = "zq.canary+77@example.org"
	pvCard   = "4111 1111 1111 1111"
	pvPhone  = "+44 20 7946 0958"
	pvIBAN   = "GB82 WEST 1234 5698 7654 32"
	pvSSN    = "219-09-9999"
	pvSecret = "sk-" + "zqcanary0123456789abcdef"
)

var pvCanaries = []string{pvEmail, pvCard, pvPhone, pvIBAN, pvSSN, pvSecret}

// pvOpen opens a store whose files are all below root.
func pvOpen(t *testing.T, root, mode string, mod func(*StoreConfig)) *MemoryStore {
	t.Helper()
	t.Setenv("HOME", filepath.Join(root, "home"))
	path := filepath.Join(root, "chroma")
	backend, err := vector.NewChromem(path, "test", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := DefaultStoreConfig(path, "test")
	cfg.Privacy = mode
	if mod != nil {
		mod(&cfg)
	}
	return NewMemoryStore(backend, &stubEmbedder{dim: 16}, cfg)
}

func pvRemember(t *testing.T, s *MemoryStore, text string, tags ...string) Memory {
	t.Helper()
	m, _, _, err := s.Remember(context.Background(), text, RememberOpts{Tags: tags})
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestPrivacyIsOffByDefault(t *testing.T) {
	s := newTestStore(t)
	m := pvRemember(t, s, "write to "+pvEmail)
	if s.Privacy() != "off" || m.Text != "write to "+pvEmail || len(m.Tags) != 0 {
		t.Errorf("%s: %q %v", s.Privacy(), m.Text, m.Tags)
	}
	if got := s.RedactText(pvEmail); got != pvEmail {
		t.Error(got)
	}
}

func TestTagMarksAndKeepsTheText(t *testing.T) {
	ctx := context.Background()
	s := pvOpen(t, t.TempDir(), "tag", nil)
	text := "write to " + pvEmail + " or " + pvPhone
	given := []string{"contact"}
	m := pvRemember(t, s, text, given...)
	want := []string{"contact", "pii:email", "pii:phone"}
	if m.Text != text || !reflect.DeepEqual(m.Tags, want) {
		t.Errorf("%q %v", m.Text, m.Tags)
	}
	if len(given) != 1 {
		t.Error("the caller's tags were changed:", given)
	}
	if got := fkMust[Memory](t)(s.GetByID(ctx, m.ID)); !reflect.DeepEqual(got.Tags, want) {
		t.Error(got.Tags)
	}
	if plain := pvRemember(t, s, "nothing personal"); len(plain.Tags) != 0 {
		t.Error(plain.Tags)
	}
	newText := "card " + pvCard
	edited := fkMust[Memory](t)(s.Edit(ctx, m.ID, EditOpts{Text: &newText}))
	if !strings.Contains(edited.Text, pvCard) || !reflect.DeepEqual(edited.Tags, append(want, "pii:card")) {
		t.Errorf("%q %v", edited.Text, edited.Tags)
	}
	if got := s.RedactText(pvEmail); got != pvEmail {
		t.Error("only the redacting tier changes a text:", got)
	}
}

func TestRedactStoresAPlaceholder(t *testing.T) {
	ctx := context.Background()
	s := pvOpen(t, t.TempDir(), "redact", nil)
	m := pvRemember(t, s, "write to "+pvEmail+" about card "+pvCard, "x")
	if m.Text != "write to [REDACTED:email] about card [REDACTED:card]" ||
		!reflect.DeepEqual(m.Tags, []string{"x", "pii:email", "pii:card"}) {
		t.Errorf("%q %v", m.Text, m.Tags)
	}
	if got := fkMust[Memory](t)(s.GetByID(ctx, m.ID)); got.Text != m.Text || got.ContentHash != ContentHash(m.Text) {
		t.Errorf("%q", got.Text)
	}
}

func TestAPIITagIsNotAddedTwice(t *testing.T) {
	s := pvOpen(t, t.TempDir(), "redact", nil)
	m := pvRemember(t, s, pvEmail, "pii:email")
	if !reflect.DeepEqual(m.Tags, []string{"pii:email"}) {
		t.Error(m.Tags)
	}
	again := "again " + pvEmail
	edited := fkMust[Memory](t)(s.Edit(context.Background(), m.ID, EditOpts{Text: &again}))
	if edited.Text != "again [REDACTED:email]" || !reflect.DeepEqual(edited.Tags, []string{"pii:email"}) {
		t.Errorf("%q %v", edited.Text, edited.Tags)
	}
}

func TestSayingItAgainIsStillRecognised(t *testing.T) {
	ctx := context.Background()
	s := pvOpen(t, t.TempDir(), "redact", nil)
	text := "write to " + pvEmail
	first, _, _, err := s.Remember(ctx, text, RememberOpts{Idempotent: true})
	if err != nil {
		t.Fatal(err)
	}
	again, _, _, err := s.Remember(ctx, text, RememberOpts{Idempotent: true})
	if err != nil || again.ID != first.ID {
		t.Fatal(again.ID, first.ID, err)
	}
	many := fkMust[[]Memory](t)(s.RememberMany(ctx, []RememberItem{{Text: text}}, 16, "", true))
	if len(many) != 1 || many[0].ID != first.ID {
		t.Errorf("%+v", many)
	}
	if n := fkMust[int](t)(s.Count(ctx)); n != 1 {
		t.Error("count", n)
	}
}

func TestAFactSaidAgainIsUnchangedWhenRedacted(t *testing.T) {
	ctx := context.Background()
	s := pvOpen(t, t.TempDir(), "redact", nil)
	if r := fkMust[FactResult](t)(s.FactAssert(ctx, "Jane", "email", pvEmail, FactOpts{})); r.Action != "created" {
		t.Fatal(r.Action)
	}
	again := fkMust[FactResult](t)(s.FactAssert(ctx, "Jane", "email", pvEmail, FactOpts{}))
	if again.Action != "unchanged" || again.Memory.FactObject != "[REDACTED:email]" ||
		strings.Contains(again.Memory.Text, pvEmail) {
		t.Errorf("%s %q %q", again.Action, again.Memory.FactObject, again.Memory.Text)
	}
}

func TestOnlyTheChosenKindsAreRedacted(t *testing.T) {
	s := pvOpen(t, t.TempDir(), "redact", func(c *StoreConfig) { c.PIIKinds = []string{"card"} })
	if m := pvRemember(t, s, pvEmail+" "+pvCard); m.Text != pvEmail+" [REDACTED:card]" {
		t.Error(m.Text)
	}
}

// A store cannot refuse to be built, so one with settings it cannot use
// refuses to write, and what it is asked to show it redacts.
func TestBadPrivacySettingsAreRefused(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		mode  string
		kinds []string
		want  string
	}{
		{"strict", nil, "privacy must be one of: off, tag, redact — got 'strict'"},
		{"redact", []string{"name"}, "unknown PII kind(s): 'name' (known: email, iban, card, ssn, phone, ip, secret)"},
	} {
		cfg := StoreConfig{Privacy: c.mode, PIIKinds: c.kinds}
		if err := CheckPrivacy(cfg); err == nil || err.Error() != c.want {
			t.Errorf("CheckPrivacy(%s, %v) = %v", c.mode, c.kinds, err)
		}
		s := pvOpen(t, t.TempDir(), c.mode, func(cfg *StoreConfig) { cfg.PIIKinds = c.kinds })
		if _, _, _, err := s.Remember(ctx, "anything", RememberOpts{}); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("Remember with %s, %v: %v", c.mode, c.kinds, err)
		}
		if n := fkMust[int](t)(s.Count(ctx)); n != 0 {
			t.Error("stored", n)
		}
		if got := s.RedactText(pvEmail); got != "[REDACTED:email]" {
			t.Error("when unsure, redact:", got)
		}
	}
	for _, cfg := range []StoreConfig{{}, {Privacy: "off"}, {Privacy: "tag"}, {Privacy: "redact", PIIKinds: []string{"ip"}},
		{Privacy: "redact", PIIKinds: []string{}}} {
		if err := CheckPrivacy(cfg); err != nil {
			t.Errorf("%+v: %v", cfg, err)
		}
	}
}

func TestAnImportedRowIsRedactedAndEmbeddedAgain(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	plain := pvOpen(t, filepath.Join(dir, "src"), "off", nil)
	pvRemember(t, plain, "write to "+pvEmail, "a")
	pvRemember(t, plain, "nothing personal")
	fkMust[FactResult](t)(plain.FactAssert(ctx, "Jane", "phone", pvPhone, FactOpts{}))
	archive := filepath.Join(dir, "out.ahkai")
	fkMust[ExportSummary](t)(plain.Export(ctx, archive, ExportOpts{IncludeVectors: true}))

	s := pvOpen(t, filepath.Join(dir, "dst"), "redact", nil)
	summary := fkMust[ImportSummary](t)(s.Import(ctx, archive, ImportOpts{}))
	if summary.Imported != 3 || len(summary.Errors) != 0 {
		t.Fatalf("%+v", summary)
	}
	byText := map[string]Memory{}
	for _, m := range fkMust[[]Memory](t)(s.ListRecent(ctx, 10, true, true)) {
		byText[m.Text] = m
		if strings.Contains(m.Text+m.FactObject, pvEmail) || strings.Contains(m.Text+m.FactObject, pvPhone) {
			t.Errorf("kept: %q %q", m.Text, m.FactObject)
		}
	}
	got, ok := byText["write to [REDACTED:email]"]
	if !ok || !reflect.DeepEqual(got.Tags, []string{"a", "pii:email"}) || got.ContentHash != ContentHash(got.Text) {
		t.Errorf("%+v", byText)
	}
	if _, ok := byText["nothing personal"]; !ok {
		t.Error("the row with nothing in it is gone")
	}
	// Said again it is the one that was imported.
	again, _, _, err := s.Remember(ctx, "write to "+pvEmail, RememberOpts{Idempotent: true})
	if err != nil || again.ID != got.ID {
		t.Error(again.ID, got.ID, err)
	}
	// Its vector is of the text as stored, not the one the archive carried.
	hits := fkMust[[]MemoryWithScore](t)(s.Recall(ctx, "write to [REDACTED:email]", 1, RecallOpts{Mode: ModeSemantic}))
	if len(hits) != 1 || hits[0].ID != got.ID {
		t.Errorf("%+v", hits)
	}
}

func TestScanReportsKindsAndNoValues(t *testing.T) {
	ctx := context.Background()
	s := newTestStore(t)
	a := pvRemember(t, s, "write to "+pvEmail+" or "+pvPhone)
	pvRemember(t, s, "nothing personal")
	b := pvRemember(t, s, "card "+pvCard)
	report := fkMust[PIIReport](t)(s.PIIScan(ctx, 50, nil))
	if report.Mode != "off" || report.Scanned != 3 || report.WithPII != 2 || report.Truncated ||
		!reflect.DeepEqual(report.ByKind, map[string]int{"card": 1, "email": 1, "phone": 1}) ||
		!reflect.DeepEqual(report.Kinds, []string{"email", "iban", "card", "ssn", "phone", "secret"}) {
		t.Errorf("%+v", report)
	}
	held := map[string][]string{}
	for _, m := range report.Memories {
		held[m.ID] = m.Kinds
	}
	if !reflect.DeepEqual(held, map[string][]string{a.ID: {"email", "phone"}, b.ID: {"card"}}) {
		t.Error(held)
	}
	body, _ := json.Marshal(report)
	for _, c := range pvCanaries {
		if bytes.Contains(body, []byte(c)) {
			t.Error("the report holds", c)
		}
	}
	for _, key := range []string{`"mode"`, `"kinds"`, `"scanned"`, `"with_pii"`, `"by_kind"`, `"memories"`, `"truncated"`, `"id"`} {
		if !bytes.Contains(body, []byte(key)) {
			t.Error("no", key, "in", string(body))
		}
	}
	short := fkMust[PIIReport](t)(s.PIIScan(ctx, 1, nil))
	if len(short.Memories) != 1 || !short.Truncated || short.WithPII != 2 {
		t.Errorf("%+v", short)
	}
	none := fkMust[PIIReport](t)(s.PIIScan(ctx, 0, nil))
	if body, _ := json.Marshal(none); !bytes.Contains(body, []byte(`"memories":[]`)) || !none.Truncated {
		t.Error(string(body))
	}
	if only := fkMust[PIIReport](t)(s.PIIScan(ctx, 50, []string{"card"})); only.WithPII != 1 {
		t.Errorf("%+v", only)
	}
	if _, err := s.PIIScan(ctx, -1, nil); err == nil {
		t.Error("a limit below zero is taken")
	}
	if _, err := s.PIIScan(ctx, 5, []string{"name"}); err == nil || !strings.Contains(err.Error(), "unknown PII kind(s)") {
		t.Error(err)
	}
}

func TestARedactingStoreFindsNothingLeft(t *testing.T) {
	s := pvOpen(t, t.TempDir(), "redact", nil)
	pvRemember(t, s, strings.Join(pvCanaries, " | "))
	if report := fkMust[PIIReport](t)(s.PIIScan(context.Background(), 50, nil)); report.WithPII != 0 || report.Scanned != 1 {
		t.Errorf("%+v", report)
	}
}

func TestDistilledFactsAreRedacted(t *testing.T) {
	s := pvOpen(t, t.TempDir(), "redact", nil)
	llm := dsLLM("Jane's address is "+pvEmail, "Jane's address is jane@example.com", "The office moved")
	plan := dsPlan(t, s, llm, DistillOpts{})
	texts := []string{}
	for _, f := range plan.Facts {
		texts = append(texts, f.Text)
	}
	// Two that differed only in the value are one now.
	if !reflect.DeepEqual(texts, []string{"Jane's address is [REDACTED:email]", "The office moved"}) {
		t.Fatal(texts)
	}
	if got := dsApply(t, s, plan); got.Added != 2 {
		t.Errorf("%+v", got)
	}
	// A plan written by hand with the value in it is still seen to be known.
	plan.Facts[0].Text = "Jane's address is " + pvEmail
	if got := dsApply(t, s, plan); got.Added != 0 || got.Unchanged != 2 {
		t.Errorf("%+v", got)
	}
	if again := dsPlan(t, s, llm, DistillOpts{}); !reflect.DeepEqual(dsActions(again), []string{"noop", "noop"}) {
		t.Error(dsActions(again))
	}
}

// pvEverythingUnder is every byte below root, gzipped files unpacked as well.
func pvEverythingUnder(t *testing.T, root string) []byte {
	t.Helper()
	var all bytes.Buffer
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		all.Write(data)
		all.WriteByte(0)
		if zr, err := gzip.NewReader(bytes.NewReader(data)); err == nil {
			// What can be read of it: a damaged tail is not the point here.
			plain, _ := io.ReadAll(zr)
			all.Write(plain)
			all.WriteByte(0)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return all.Bytes()
}

// The tier's gate: with privacy = "redact", a value planted through every way
// in is nowhere below the store directory afterwards, nor in what is logged.
func TestNoCanaryReachesTheDisk(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	var logged bytes.Buffer
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })

	// An archive written by a store without the tier, outside root.
	outside := t.TempDir()
	plain := pvOpen(t, outside, "off", nil)
	line := strings.Join(pvCanaries, " | ")
	pvRemember(t, plain, "imported "+line)
	fkMust[FactResult](t)(plain.FactAssert(ctx, "Joan", "phone", pvPhone, FactOpts{}))
	archive := filepath.Join(outside, "plain.ahkai")
	fkMust[ExportSummary](t)(plain.Export(ctx, archive, ExportOpts{IncludeVectors: true}))

	s := pvOpen(t, root, "redact", func(c *StoreConfig) {
		c.Corecall, c.FeedbackLogQueries, c.AutoEntities = true, true, true
		c.GapOnMiss, c.GapThreshold = GapMiss, GapThreshold
		c.ImplicitFeedback, c.KeepRecallsOnDisk = true, true
	})
	first, _, _, err := s.Remember(ctx, "remembered "+line, RememberOpts{Tags: []string{"t"}, Source: "note"})
	if err != nil {
		t.Fatal(err)
	}
	fkMust[[]Memory](t)(s.RememberMany(ctx, []RememberItem{{Text: "batched " + line}, {Text: "second " + pvEmail}}, 16, "", false))
	edited := "edited " + line
	fkMust[Memory](t)(s.Edit(ctx, first.ID, EditOpts{Text: &edited}))
	if err := s.Supersede(ctx, first.ID, pvRemember(t, s, "superseding "+line).ID); err != nil {
		t.Fatal(err)
	}
	fkMust[IngestResult](t)(s.Ingest(ctx, "# Notes\n\nFirst paragraph with "+line+".\n\nAnother with "+pvEmail+".\n",
		IngestOpts{Source: "text:notes"}))
	fkMust[FactResult](t)(s.FactAssert(ctx, "Jane", "email", pvEmail, FactOpts{}))
	fkMust[FactResult](t)(s.FactAssert(ctx, "Jane", "phone", pvPhone, FactOpts{}))
	if _, _, err := s.DiaryWrite(ctx, DiaryEntry{Agent: "agent", Entry: "spoke to " + line}); err != nil {
		t.Fatal(err)
	}
	fkMust[CheckpointResult](t)(s.Checkpoint(ctx,
		[]CheckpointItem{{RememberItem: RememberItem{Text: "checkpointed " + line}}},
		&DiaryEntry{Agent: "a", Entry: "entry " + pvEmail}, 0.9))
	kept := pvRemember(t, s, "to be asked about "+line)
	fkMust[[]MemoryWithScore](t)(s.Recall(ctx, "who is "+pvEmail, 5, RecallOpts{}))
	fkMust[PackResult](t)(s.RecallPack(ctx, "who is "+line, PackOpts{}))
	if _, isNew, err := s.GapOpen(ctx, "what is known of "+line, []string{"t"}, nil); err != nil || !isNew {
		t.Fatal(isNew, err)
	}
	s.NoteRecall(ctx, "who can be reached at "+pvEmail, nil, false, false)
	if open := fkMust[[]Memory](t)(s.GapList(ctx, "open", 50)); len(open) != 2 {
		t.Fatalf("%d gap(s) open", len(open))
	}
	s.NoteRecall(ctx, "who is "+line, []string{kept.ID}, false, true)
	if n, err := s.NoteUse(ctx, []string{kept.ID}, "opened"); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	if _, err := os.Stat(RecallsPath(s.cfg.Path, s.cfg.Collection)); err != nil {
		t.Fatal(err)
	}
	merged := pvRemember(t, s, "merge me "+pvCard)
	fkMust[Memory](t)(s.Merge(ctx, kept.ID, merged.ID, ""))
	if ok, err := s.Trash(ctx, pvRemember(t, s, "trashed "+line).ID); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := s.Forget(ctx, pvRemember(t, s, "forgotten "+line).ID); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if ok, err := s.Undo(ctx, s.Journal().Tail(1, ReadOpts{})[0]); err != nil || !ok {
		t.Fatal(ok, err)
	}
	plan := fkMust[DistillPlan](t)(s.DistillTurns(ctx, dsTalk, dsLLM("distilled "+line, "Jane writes from "+pvEmail),
		DistillOpts{Apply: true}))
	planFile, _ := json.Marshal(plan)
	if err := os.WriteFile(filepath.Join(root, "plan.json"), planFile, 0o600); err != nil {
		t.Fatal(err)
	}
	// What the features that came after the tier write: a question logged with
	// feedback, rows and a gap written within a scope, a backup of all of it,
	// the receipt of an erasure, and what a full store moves to the trash.
	if rated := fkMust[[]Memory](t)(s.Feedback(ctx, []string{kept.ID}, FeedbackHelpful,
		FeedbackOpts{Query: "who is " + line})); len(rated) != 1 {
		t.Fatalf("feedback rated %d", len(rated))
	}
	alice := fkMust[*MemoryStore](t)(s.Scoped(Scope{OwnerID: "alice"}))
	pvRemember(t, alice, "alice wrote "+line)
	fkMust[[]Memory](t)(alice.RememberMany(ctx, []RememberItem{{Text: "alice batched " + line}}, 16, "", false))
	if _, _, err := alice.GapOpen(ctx, "what does alice know of "+line, nil, nil); err != nil {
		t.Fatal(err)
	}
	fkMust[FactResult](t)(alice.FactAssert(ctx, "Alice", "email", pvEmail, FactOpts{}))
	fkMust[[]Memory](t)(alice.Feedback(ctx, []string{pvRemember(t, alice, "rated "+pvIBAN).ID}, FeedbackWrong,
		FeedbackOpts{Query: "is it " + pvIBAN}))
	backup := fkMust[BackupSummary](t)(s.Backup(ctx, filepath.Join(root, "backups"), BackupOpts{Label: "before the erasure"}))
	if backup.Sidecars == 0 {
		t.Fatalf("%+v", backup)
	}
	receipt := fkMust[map[string]any](t)(s.EraseScope(ctx, Scope{OwnerID: "alice"}, EraseOpts{Apply: true}))
	if receipt["applied"] != true {
		t.Fatalf("%v", receipt)
	}
	if _, err := os.Stat(fmt.Sprint(receipt["receipt"])); err != nil {
		t.Fatal(err)
	}
	small, err := vector.NewChromem(s.cfg.Path, "small", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = small.Close() })
	capped := DefaultStoreConfig(s.cfg.Path, "small")
	capped.Privacy, capped.MaxMemories, capped.QuotaPolicy, capped.QuotaHeadroom = "redact", 3, "lru", 1
	full := NewMemoryStore(small, &stubEmbedder{dim: 16}, capped)
	for i := 0; i < 6; i++ {
		pvRemember(t, full, fmt.Sprintf("crowded out %d %s", i, line))
	}
	if moved := fkMust[[]TrashEntry](t)(full.TrashList()); len(moved) == 0 {
		t.Fatal("the full store moved nothing to the trash")
	}

	if summary := fkMust[ImportSummary](t)(s.Import(ctx, archive, ImportOpts{})); summary.Imported != 2 {
		t.Fatalf("%+v", summary)
	}
	fkMust[ExportSummary](t)(s.Export(ctx, filepath.Join(root, "export.ahkai"), ExportOpts{IncludeVectors: true}))
	fkMust[PackResult](t)(s.WakeupPack(ctx, WakeupOpts{}))
	if err := s.Journal().rotate(); err != nil {
		t.Fatal(err)
	}
	pvRemember(t, s, "after the rotation "+line)
	if folded := fkMust[CompactSummary](t)(s.CompactJournal(ctx, CompactOpts{Before: nowFloat() + 1})); folded.Snapshots == 0 {
		t.Fatalf("%+v", folded)
	}
	pvRemember(t, s, "after the compaction "+line)
	if err := s.FlushCorecall(); err != nil {
		t.Fatal(err)
	}
	report := fkMust[PIIReport](t)(s.PIIScan(ctx, 50, nil))
	if report.WithPII != 0 || report.Scanned < 10 {
		t.Errorf("%+v", report)
	}

	found := append(pvEverythingUnder(t, root), logged.Bytes()...)
	for _, placeholder := range []string{"REDACTED:email", "REDACTED:card", "REDACTED:phone", "REDACTED:iban",
		"REDACTED:ssn", "REDACTED:api-key"} {
		if !bytes.Contains(found, []byte(placeholder)) {
			t.Errorf("the search does not reach the stored text: no %s", placeholder)
		}
	}
	for _, canary := range pvCanaries {
		quoted, _ := json.Marshal(canary)
		for _, form := range [][]byte{[]byte(canary), quoted[1 : len(quoted)-1]} {
			if at := bytes.Index(found, form); at >= 0 {
				t.Errorf("%s is kept: …%s…", canary, found[max(at-80, 0):min(at+80, len(found))])
			}
		}
	}
}

// Otherwise the test above proves nothing.
func TestTheSameWritesDoReachTheDiskWithoutTheTier(t *testing.T) {
	root := t.TempDir()
	s := pvOpen(t, root, "off", nil)
	pvRemember(t, s, "remembered "+pvEmail)
	if !bytes.Contains(pvEverythingUnder(t, root), []byte(pvEmail)) {
		t.Error("the value is not found where it is kept")
	}
}
