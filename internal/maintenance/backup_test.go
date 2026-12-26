package maintenance

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func TestScheduledBackups(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store := openCapped(t, dir, 0, "")
	if _, _, _, err := store.Remember(ctx, "one", memory.RememberOpts{}); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(dir, "b")
	now := float64(time.Now().Unix())
	tick := func(name string, at float64, every float64, keep int) TickResult {
		t.Helper()
		return Tick(ctx, store, store, Config{DecayEvery: -1, PurgeEvery: -1, BackupEvery: every,
			BackupKeep: keep, BackupDir: folder}, filepath.Join(dir, name+".json"), at)
	}
	count := func() int {
		entries, _ := os.ReadDir(folder)
		return len(entries)
	}

	// Off unless asked for: the zero value is no schedule.
	if res := tick("off", now, 0, 0); res.RanBackup || res.Err != nil || count() != 0 {
		t.Fatalf("%+v", res)
	}
	first := tick("a", now, 3600, 2)
	if !first.RanBackup || first.BackupPath == "" || first.BackupErr != nil || count() != 1 {
		t.Fatalf("%+v", first)
	}
	if info, err := memory.VerifyBackup(first.BackupPath); err != nil || !info.Auto {
		t.Fatalf("%+v %v", info, err)
	}
	if again := tick("a", now+1, 3600, 2); again.RanBackup {
		t.Fatalf("a second backup within the hour: %+v", again)
	}
	if st := LoadState(StatePath(dir, "a")); st.LastBackupAt != now {
		t.Fatalf("state: %+v", st)
	}
	// The schedule of another collection of the same store finds it done.
	second := tick("b", now+1, 3600, 7)
	if !second.RanBackup || second.BackupPath != "" || second.BackupErr != nil || count() != 1 {
		t.Fatalf("%+v", second)
	}
	// Rotation keeps the newest of those the schedule made, and no others.
	asked, err := store.Backup(ctx, folder, memory.BackupOpts{})
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := store.Backup(ctx, folder, memory.BackupOpts{Auto: true}); err != nil {
			t.Fatal(err)
		}
	}
	later := tick("a", now+7200, 3600, 2)
	if later.BackupPath == "" || later.BackupErr != nil {
		t.Fatalf("%+v", later)
	}
	if _, err := os.Stat(asked.Path); err != nil || count() != 3 {
		t.Fatalf("%d left, the one somebody asked for: %v", count(), err)
	}
	if _, err := os.Stat(later.BackupPath); err != nil {
		t.Fatalf("the newest was pruned: %v", err)
	}

	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	failed := Tick(ctx, store, store, Config{DecayEvery: -1, PurgeEvery: -1, BackupEvery: 60, BackupDir: file},
		filepath.Join(dir, "c.json"), now)
	if !failed.RanBackup || failed.BackupErr == nil || failed.Err != nil {
		t.Fatalf("%+v", failed)
	}
	if st := LoadState(StatePath(dir, "c")); st.LastBackupAt != 0 {
		t.Fatalf("a failed backup counts as made: %+v", st)
	}
}

// StatePath is the state file a test names.
func StatePath(dir, name string) string { return filepath.Join(dir, name+".json") }
