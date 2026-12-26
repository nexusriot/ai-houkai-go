package memory

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// gateSpy is the backend under the store, noting every write that did not
// come through the gateway.
type gateSpy struct {
	vector.Backend
	mu      sync.Mutex
	seen    map[string]bool
	outside []string
}

func (b *gateSpy) note(ctx context.Context, name string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.seen[name] = true
	if !inGateway(ctx) {
		b.outside = append(b.outside, name)
	}
}

func (b *gateSpy) Add(ctx context.Context, items []vector.Item) error {
	b.note(ctx, "add")
	return b.Backend.Add(ctx, items)
}

func (b *gateSpy) UpdateMetadata(ctx context.Context, id string, meta map[string]string) error {
	b.note(ctx, "update")
	return b.Backend.UpdateMetadata(ctx, id, meta)
}

func (b *gateSpy) UpdateMetadataMany(ctx context.Context, patches []vector.MetadataPatch) (int, error) {
	b.note(ctx, "update")
	return b.Backend.UpdateMetadataMany(ctx, patches)
}

func (b *gateSpy) Delete(ctx context.Context, ids []string) error {
	b.note(ctx, "delete")
	return b.Backend.Delete(ctx, ids)
}

func newSpiedStore(t *testing.T) (*MemoryStore, *gateSpy) {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "store")
	backend, err := vector.NewChromem(dir, "test", 16)
	if err != nil {
		t.Fatal(err)
	}
	spy := &gateSpy{Backend: backend, seen: map[string]bool{}}
	cfg := DefaultStoreConfig(dir, "test")
	cfg.JournalPath = filepath.Join(filepath.Dir(dir), "journal.log")
	return NewMemoryStore(spy, &stubEmbedder{dim: 16}, cfg), spy
}

func lastEntry(t *testing.T, s *MemoryStore) JournalEntry {
	t.Helper()
	tail := s.Journal().Tail(1, ReadOpts{})
	if len(tail) != 1 {
		t.Fatal("the journal is empty")
	}
	return tail[0]
}

func TestEveryPublicWriteUsesTheGateway(t *testing.T) {
	s, spy := newSpiedStore(t)
	ctx := context.Background()
	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	mems, err := s.RememberMany(ctx, []RememberItem{{Text: "alpha one"}, {Text: "beta two"},
		{Text: "gamma three"}, {Text: "delta four"}}, 128, PolicyIgnore, false)
	ok(err)
	a, b, c, d := mems[0], mems[1], mems[2], mems[3]
	_, _, _, err = s.Remember(ctx, "alpha one", RememberOpts{Idempotent: true})
	ok(err)
	_, err = s.Recall(ctx, "alpha", 2, RecallOpts{})
	ok(err)
	_, err = s.Edit(ctx, a.ID, EditOpts{Text: strp("alpha uno")})
	ok(err)
	_, err = s.Edit(ctx, a.ID, EditOpts{Importance: Float32Ptr(0.9)})
	ok(err)
	_, err = s.Undo(ctx, lastEntry(t, s))
	ok(err)
	ok(s.Link(ctx, a.ID, b.ID, ""))
	_, err = s.Unlink(ctx, a.ID, b.ID, "")
	ok(err)
	_, err = s.Undo(ctx, lastEntry(t, s))
	ok(err)
	ok(s.Link(ctx, b.ID, c.ID, RelRefines))
	ok(s.Supersede(ctx, c.ID, d.ID))
	_, err = s.Restore(ctx, c.ID)
	ok(err)
	_, err = s.Merge(ctx, a.ID, b.ID, "")
	ok(err)
	_, err = s.RenameTag(ctx, "x", "y")
	ok(err)
	_, err = s.Trash(ctx, d.ID)
	ok(err)
	_, _, err = s.TrashRestore(ctx, d.ID)
	ok(err)
	_, err = s.Forget(ctx, d.ID)
	ok(err)
	_, err = s.Undo(ctx, lastEntry(t, s))
	ok(err)
	ttl := 0.001
	_, _, _, err = s.Remember(ctx, "short lived", RememberOpts{TTLSeconds: &ttl})
	ok(err)
	_, err = s.PurgeExpired(ctx, nowFloat()+5, false)
	ok(err)
	_, _, err = s.DiaryWrite(ctx, DiaryEntry{Agent: "tester", Entry: "an entry"})
	ok(err)
	_, err = s.Checkpoint(ctx, []CheckpointItem{{RememberItem: RememberItem{Text: "one more thing to remember"}}}, nil, 0.9)
	ok(err)
	_, err = s.FactAssert(ctx, "Ann", "works_at", "Initech", FactOpts{})
	ok(err)
	_, err = s.FactAssert(ctx, "Ann", "works_at", "Umbrella", FactOpts{})
	ok(err)
	_, err = s.FactRetract(ctx, "Ann", "works_at", "", nil)
	ok(err)
	_, err = s.BackfillEntities(ctx, true)
	ok(err)
	_, err = s.Feedback(ctx, []string{a.ID}, FeedbackHelpful, FeedbackOpts{})
	ok(err)
	archive := filepath.Join(t.TempDir(), "out.ahkai")
	_, err = s.Export(ctx, archive, ExportOpts{IncludeSuperseded: true})
	ok(err)
	_, err = s.Import(ctx, archive, ImportOpts{OnConflict: ImportOverwrite})
	ok(err)
	_, err = s.Import(ctx, archive, ImportOpts{OnConflict: ImportRename})
	ok(err)
	_, err = s.RebuildVectors(ctx)
	ok(err)
	_, err = s.Nuke(ctx)
	ok(err)

	if len(spy.outside) != 0 {
		t.Errorf("writes made outside the gateway: %v", spy.outside)
	}
	var seen []string
	for name := range spy.seen {
		seen = append(seen, name)
	}
	sort.Strings(seen)
	if strings.Join(seen, ",") != "add,delete,update" {
		t.Errorf("kinds of write seen = %v", seen)
	}
}

// RebuildVectors wrote past the gateway: no write lock, so a backup could
// copy a collection half re-embedded.
func TestRebuildUsesTheGateway(t *testing.T) {
	s, spy := newSpiedStore(t)
	ctx := context.Background()
	if _, _, _, err := s.Remember(ctx, "a fact", RememberOpts{}); err != nil {
		t.Fatal(err)
	}
	spy.outside = nil
	if n, err := s.RebuildVectors(ctx); err != nil || n != 1 {
		t.Fatalf("rebuild = %d, %v", n, err)
	}
	if len(spy.outside) != 0 {
		t.Errorf("rebuild wrote outside the gateway: %v", spy.outside)
	}
	if blockedByExclusive(t, s, func() {
		if _, err := s.RebuildVectors(ctx); err != nil {
			t.Error(err)
		}
	}) == false {
		t.Error("a rebuild did not wait for the holder of the whole store")
	}
}

var directWrite = regexp.MustCompile(`rawBackend\.(Add|UpdateMetadata|UpdateMetadataMany|Delete)\(`)

func TestNoFileWritesToTheBackendDirectly(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	// The gateway and the upkeep of the link index it calls.
	allowed := map[string]bool{"guard.go": true, "linkindex.go": true}
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") || allowed[name] {
			continue
		}
		src, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(src), "\n") {
			if directWrite.MatchString(line) {
				t.Errorf("%s:%d writes to the backend past the gateway", name, i+1)
			}
		}
	}
}

// blockedByExclusive reports whether action waits while the store is held as
// a whole.
func blockedByExclusive(t *testing.T, s *MemoryStore, action func()) bool {
	t.Helper()
	held, release, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		err := s.WithExclusiveWrites(context.Background(), 10*time.Second, func(context.Context) error {
			close(held)
			<-release
			return nil
		})
		if err != nil {
			t.Error(err)
		}
	}()
	select {
	case <-held:
	case <-time.After(10 * time.Second):
		t.Fatal("the store could not be had alone")
	}
	go func() {
		defer wg.Done()
		action()
		close(done)
	}()
	waited := false
	select {
	case <-done:
	case <-time.After(300 * time.Millisecond):
		waited = true
	}
	close(release)
	wg.Wait()
	return waited
}

func TestWritesWaitForAnExclusiveHolder(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	m, _, _, err := s.Remember(ctx, "a fact", RememberOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if !blockedByExclusive(t, s, func() {
		if _, err := s.Edit(ctx, m.ID, EditOpts{Importance: Float32Ptr(0.1)}); err != nil {
			t.Error(err)
		}
	}) {
		t.Error("an edit did not wait")
	}
	if got, _ := s.GetByID(ctx, m.ID); got.Importance > 0.11 {
		t.Errorf("the edit was lost: importance %v", got.Importance)
	}
}

func TestAccessCountersDoNotWait(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	m, _, _, err := s.Remember(ctx, "a fact", RememberOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if blockedByExclusive(t, s, func() {
		if err := s.touchMany(ctx, []*Memory{&m}); err != nil {
			t.Error(err)
		}
	}) {
		t.Error("an access counter waited for a backup")
	}
}

func TestAnExclusiveHolderWritesWithoutWaitingForItself(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	finished := make(chan error, 1)
	go func() {
		finished <- s.WithExclusiveWrites(ctx, time.Second, func(ctx context.Context) error {
			m, _, _, err := s.Remember(ctx, "written while alone", RememberOpts{})
			if err != nil {
				return err
			}
			if _, err := s.Edit(ctx, m.ID, EditOpts{Importance: Float32Ptr(0.2)}); err != nil {
				return err
			}
			if _, err := s.Trash(ctx, m.ID); err != nil {
				return err
			}
			if _, found, err := s.TrashRestore(ctx, m.ID); err != nil || !found {
				return errors.Join(err, errors.New("not restored"))
			}
			// Taking it again inside is the same hold.
			return s.WithExclusiveWrites(ctx, 0, func(ctx context.Context) error {
				_, err := s.Forget(ctx, m.ID)
				return err
			})
		})
	}()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the holder of the store waits for itself")
	}
}

func TestExclusiveWritesReportABusyStore(t *testing.T) {
	s := newTestStore(t)
	release, _, err := sidecar.WriteLock(s.WriteLockPath(), true, -1)
	if err != nil {
		t.Fatal(err)
	}
	ran := false
	err = s.WithExclusiveWrites(context.Background(), 50*time.Millisecond, func(context.Context) error {
		ran = true
		return nil
	})
	release()
	var busy *StoreBusyError
	if ran || !errors.Is(err, ErrStoreBusy) || !errors.As(err, &busy) {
		t.Fatalf("ran=%v err=%v", ran, err)
	}
	if want := `collection 'test' was being written for 0.05 s; try again`; err.Error() != want {
		t.Errorf("error = %q, want %q", err, want)
	}
	if err := s.WithExclusiveWrites(context.Background(), 50*time.Millisecond,
		func(context.Context) error { return nil }); err != nil {
		t.Errorf("a free store: %v", err)
	}
	// From inside a write it cannot be had: the write would wait for itself.
	ctx, done, err := s.whole(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer done()
	if err := s.WithExclusiveWrites(ctx, 0, func(context.Context) error { return nil }); err == nil ||
		errors.Is(err, ErrStoreBusy) {
		t.Errorf("inside a write: %v", err)
	}
}

// TrashRestore took the trash lock before the write lock, the other way round
// from a writer trashing a row: with a backup waiting in between, each waited
// for the other.
func TestTrashRestoreTakesTheWriteLockFirst(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	m, _, _, err := s.Remember(ctx, "to be trashed", RememberOpts{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Trash(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	if !blockedByExclusive(t, s, func() {
		// While the store is held as a whole the restore must not sit on
		// the trash lock.
		go func() {
			time.Sleep(100 * time.Millisecond)
			asked := time.Now()
			unlock, err := s.lockTrash()
			if err != nil {
				t.Error(err)
				return
			}
			unlock()
			if waited := time.Since(asked); waited > 150*time.Millisecond {
				t.Errorf("the restore held the trash lock while it waited for the write lock (%v)", waited)
			}
		}()
		if _, found, err := s.TrashRestore(ctx, m.ID); err != nil || !found {
			t.Errorf("restore: found=%v err=%v", found, err)
		}
	}) {
		t.Error("the restore did not wait for the holder of the whole store")
	}
	if _, err := s.GetByID(ctx, m.ID); err != nil {
		t.Errorf("not restored: %v", err)
	}
}

func TestAReadOnlyStoreTakesNoWriteLock(t *testing.T) {
	s := newTestStore(t)
	s.EnterReadOnly()
	if blockedByExclusive(t, s, func() {
		if _, _, _, err := s.Remember(context.Background(), "x", RememberOpts{}); !errors.Is(err, ErrReadOnly) {
			t.Errorf("err = %v", err)
		}
	}) {
		t.Error("a refused write waited for the lock")
	}
}
