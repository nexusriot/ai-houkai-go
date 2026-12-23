package sidecar

import (
	"os"
	"path/filepath"
	"testing"
)

func TestKeysFollowTheRealPath(t *testing.T) {
	root := t.TempDir()
	store, link := filepath.Join(root, "store"), filepath.Join(root, "link")
	if err := os.Mkdir(store, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(store, link); err != nil {
		t.Skip(err)
	}
	if StoreKey(store, "a") != StoreKey(link, "a") || StoreKey(store, "a") != StoreKey(store+"/../store", "a") {
		t.Error("two spellings of one store have different keys")
	}
	if StoreKey(store, "a") == StoreKey(store, "b") || StoreKey(store, "a") == SharedKey(store, "a") {
		t.Error("keys that must differ are equal")
	}
	// Computed by the Python store_key("/nonexistent/chroma", "docs").
	if got := SharedKey("/nonexistent/chroma", "docs"); got != "92bff266be98" {
		t.Errorf("SharedKey = %s", got)
	}
}

func TestReadJSON(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "x.json")
	if got, err := ReadJSON(path); got != nil || err != nil {
		t.Errorf("absent file: %v %v", got, err)
	}
	if err := WriteJSON(path, map[string]string{"k": "<é>"}); err != nil {
		t.Fatal(err)
	}
	if got, err := ReadJSON(path); err != nil || got["k"] != "<é>" {
		t.Errorf("round trip: %v %v", got, err)
	}
	for _, body := range []string{"{bad", "[1]", "null", "", "{\"k\":\"\xff\"}"} {
		if err := WriteText(path, body); err != nil {
			t.Fatal(err)
		}
		if got, err := ReadJSON(path); got != nil || err != nil {
			t.Errorf("%q: %v %v", body, got, err)
		}
	}
	// Every unreadable body was kept, and no temporary file was left.
	files, err := os.ReadDir(filepath.Dir(path))
	if err != nil || len(files) != 5 {
		t.Errorf("left behind: %v %v", files, err)
	}
	// A file that cannot be read is reported, not moved.
	if err := os.Mkdir(path, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := ReadJSON(path); err == nil {
		t.Error("an unreadable path was reported as absent")
	}
}

func TestLock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "x.lock")
	release, err := Lock(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := TryLock(path); ok || err != nil {
		t.Errorf("a held lock was taken: %v %v", ok, err)
	}
	release()
	release() // releasing twice is harmless
	again, ok, err := TryLock(path)
	if !ok || err != nil {
		t.Fatalf("a free lock was refused: %v %v", ok, err)
	}
	again()
}

func TestPidAlive(t *testing.T) {
	if !PidAlive(os.Getpid()) {
		t.Error("this process is not alive")
	}
}
