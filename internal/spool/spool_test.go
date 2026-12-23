package spool

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
)

const coll = "docs"

// newStore gives a private queue and a store path; nothing opens the store.
func newStore(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv(Env, filepath.Join(dir, "spool"))
	return filepath.Join(dir, "db", "chroma")
}

func checkpoint(t *testing.T, store, key string) string {
	t.Helper()
	path, err := Enqueue(store, coll, KindCheckpoint, CheckpointPayload{
		Agent: "claude-code", SessionID: "s", Project: "p", Entry: "did <things>",
		IdempotencyKey: key}, "checkpoint:"+key)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func pending(t *testing.T, store string) []*Job {
	t.Helper()
	jobs, err := Pending(store, coll)
	if err != nil {
		t.Fatal(err)
	}
	return jobs
}

func TestAWaitingJobIsNotQueuedTwice(t *testing.T) {
	store := newStore(t)
	if has, err := HasPending(store, coll); has || err != nil {
		t.Fatalf("empty queue: %v, %v", has, err)
	}
	if checkpoint(t, store, "s:1") == "" || checkpoint(t, store, "s:1") != "" ||
		checkpoint(t, store, "s:2") == "" {
		t.Fatal("dedupe by key")
	}
	var keys []string
	for _, j := range pending(t, store) {
		var p CheckpointPayload
		if err := j.Decode(&p); err != nil {
			t.Fatal(err)
		}
		keys = append(keys, p.IdempotencyKey)
	}
	if strings.Join(keys, " ") != "s:1 s:2" {
		t.Fatalf("order: %v", keys)
	}
	for range 2 {
		if p, err := Enqueue(store, coll, KindWakeupRefresh, struct{}{}, ""); p == "" || err != nil {
			t.Fatalf("no key, no dedupe: %q, %v", p, err)
		}
	}
	if has, err := HasPending(store, coll); !has || err != nil {
		t.Fatalf("filled queue: %v, %v", has, err)
	}
}

func TestTheFileOnDisk(t *testing.T) {
	store := newStore(t)
	path := checkpoint(t, store, "s:1")
	if !regexp.MustCompile(`^\d{20}-[0-9a-f]{8}-5656912df558e71f\.json$`).MatchString(filepath.Base(path)) {
		t.Fatalf("name: %s", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	created := regexp.MustCompile(`"created_at": [0-9.e+]+`)
	want := `{
  "v": 1,
  "kind": "checkpoint",
  "created_at": 0,
  "attempts": 0,
  "dedupe_key": "checkpoint:s:1",
  "payload": {
    "agent": "claude-code",
    "session_id": "s",
    "project": "p",
    "entry": "did <things>",
    "topic": null,
    "idempotency_key": "s:1"
  }
}
`
	if got := created.ReplaceAllString(string(data), `"created_at": 0`); got != want {
		t.Fatalf("got %s", got)
	}
}

func TestUnknownKindsAreRefused(t *testing.T) {
	_, err := Enqueue(newStore(t), coll, "nope", struct{}{}, "")
	if err == nil || err.Error() !=
		"kind must be one of: checkpoint, transcript, wakeup_refresh — got 'nope'" {
		t.Fatalf("got %v", err)
	}
}

func TestAJobThatKeepsFailingIsSetAside(t *testing.T) {
	store := newStore(t)
	path := checkpoint(t, store, "s:1")
	// A field this version does not know survives being rewritten.
	raw, err := sidecar.ReadJSON(path)
	if err != nil {
		t.Fatal(err)
	}
	raw["later"] = "kept"
	if err := sidecar.WriteJSON(path, raw); err != nil {
		t.Fatal(err)
	}
	for attempt := 1; attempt <= MaxAttempts; attempt++ {
		gaveUp, err := RecordFailure(pending(t, store)[0], "boom")
		if err != nil || gaveUp != (attempt == MaxAttempts) {
			t.Fatalf("attempt %d: %v, %v", attempt, gaveUp, err)
		}
	}
	failed, err := Failed(store, coll)
	if err != nil || len(failed) != 1 || failed[0].Attempts != 3 || failed[0].Error != "boom" ||
		len(pending(t, store)) != 0 {
		t.Fatalf("failed: %+v, %v", failed, err)
	}
	if n, err := RetryFailed(store, coll); n != 1 || err != nil {
		t.Fatalf("retry: %d, %v", n, err)
	}
	job := pending(t, store)[0]
	if job.Attempts != 0 || job.DedupeKey != "checkpoint:s:1" || job.CreatedAt == 0 ||
		string(job.raw["later"]) != `"kept"` {
		t.Fatalf("queued again: %+v", job)
	}
}

func TestFailedJobsExpire(t *testing.T) {
	store := newStore(t)
	checkpoint(t, store, "s:1")
	job := pending(t, store)[0]
	job.Attempts = 2
	if gaveUp, err := RecordFailure(job, "x"); !gaveUp || err != nil {
		t.Fatal(gaveUp, err)
	}
	for _, c := range []struct {
		days, dropped int
	}{{0, 0}, {29, 0}, {31, 1}, {31, 0}} {
		n, err := PruneFailed(store, coll, time.Now().AddDate(0, 0, c.days))
		if n != c.dropped || err != nil {
			t.Fatalf("after %d days: %d, %v", c.days, n, err)
		}
	}
}

func TestAnUnusableJobIsQuarantined(t *testing.T) {
	for _, body := range []string{"{broken", "[]", "null", "{}", `{"kind": "checkpoint"}`,
		`{"kind": "checkpoint", "payload": 1}`, "\xff"} {
		store := newStore(t)
		path := checkpoint(t, store, "s:1")
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := pending(t, store); len(got) != 0 {
			t.Errorf("%q: %+v", body, got)
		}
		if aside, _ := filepath.Glob(path + ".corrupt-*"); len(aside) != 1 {
			t.Errorf("%q was not kept: %v", body, aside)
		}
		if st, err := GetStatus(store, coll); st.Pending != 0 || err != nil {
			t.Errorf("%q: %+v, %v", body, st, err)
		}
	}
}

func TestStatus(t *testing.T) {
	store := newStore(t)
	st, err := GetStatus(store, coll)
	if err != nil || st != (Status{}) {
		t.Fatalf("untouched: %+v, %v", st, err)
	}
	checkpoint(t, store, "s:1")
	release, ok, err := sidecar.TryLock(DrainLock(store, coll))
	if !ok || err != nil {
		t.Fatal(ok, err)
	}
	release()
	st, err = GetStatus(store, coll)
	if err != nil || st.Pending != 1 || st.LastDrainAt == nil || st.OldestAgeSeconds == nil ||
		*st.OldestAgeSeconds > 60 {
		t.Fatalf("one waiting: %+v, %v", st, err)
	}
	data, _ := json.Marshal(Status{})
	if string(data) != `{"pending":0,"failed":0,"server_present":false,"last_drain_at":null,"oldest_age_seconds":null}` {
		t.Fatalf("json: %s", data)
	}
}

const holderEnv = "SPOOL_TEST_HOLD_PRESENCE"

// TestMain doubles as the server process that TestPresence kills.
func TestMain(m *testing.M) {
	if store := os.Getenv(holderEnv); store != "" {
		claim, err := HoldPresence(store, coll)
		if err != nil {
			os.Exit(1)
		}
		_, _ = os.Stdout.WriteString("held\n")
		time.Sleep(time.Minute)
		_ = claim.Close()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestPresence(t *testing.T) {
	if !AutoDrain {
		t.Skip("needs flock")
	}
	store := newStore(t)
	expect := func(want bool, when string) {
		t.Helper()
		if got, err := ServerPresent(store, coll); got != want || err != nil {
			t.Fatalf("%s: %v, %v", when, got, err)
		}
	}
	expect(false, "no server yet")
	one, err := HoldPresence(store, coll)
	if err != nil {
		t.Fatal(err)
	}
	two, err := HoldPresence(store, coll)
	if err != nil {
		t.Fatal(err)
	}
	_ = one.Close()
	expect(true, "one of two left")
	_ = two.Close()
	_ = two.Close()
	expect(false, "both left")

	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), holderEnv+"="+store)
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	_, _ = out.Read(buf)
	expect(true, "another process holds it")
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	expect(false, "that process was killed")
}

func TestSnapshot(t *testing.T) {
	store := newStore(t)
	read := func(age time.Duration) string { return ReadSnapshot(store, coll, age) }
	if err := WriteSnapshot(store, coll, ""); err != nil || read(time.Minute) != "" {
		t.Fatalf("nothing to remove: %v", err)
	}
	if err := WriteSnapshot(store, coll, "## What\na fact"); err != nil {
		t.Fatal(err)
	}
	if read(time.Minute) != "## What\na fact" || read(-time.Second) != "" {
		t.Fatal("reading by age")
	}
	path := WakeupPath(store, coll)
	if filepath.Dir(path) != filepath.Dir(store) {
		t.Fatalf("kept beside the store: %s", path)
	}
	for _, body := range []string{"a fact", "<!-- generated_at=1 -->\nx",
		"<!-- ai-houkai wake-up, generated_at=1 -->\nold", "\xff"} {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := read(time.Hour); got != "" {
			t.Errorf("%q: %q", body, got)
		}
	}
	if err := WriteSnapshot(store, coll, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("empty text removes it: %v", err)
	}
}
