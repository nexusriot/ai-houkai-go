package httpserver_test

import (
	"encoding/json"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/httpserver"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func TestBackupRoute(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ts, store := newTestServer(t, roughToken)
	if status, _ := roughCall(t, ts.URL, "POST", "/memories", []byte(`{"text":"one"}`)); status != 201 {
		t.Fatalf("remember: %d", status)
	}
	dir := filepath.Join(t.TempDir(), "backups")
	body, _ := json.Marshal(map[string]any{"path": dir})
	status, made := roughCall(t, ts.URL, "POST", "/backup", body)
	if status != 200 {
		t.Fatalf("%d %v", status, made)
	}
	path, _ := made["path"].(string)
	collections, _ := made["collections"].([]any)
	if !strings.HasPrefix(path, dir) || !strings.HasSuffix(path, ".ahkbak") || len(collections) != 1 ||
		made["quiesced"] != true || made["sidecars"] == 0.0 || made["journal_head_seq"] != 1.0 {
		t.Fatalf("%v", made)
	}
	first, _ := collections[0].(map[string]any)
	if first["name"] != "test" || first["count"] != 1.0 || first["vectors"] != true || len(first) != 3 {
		t.Fatalf("%v", first)
	}
	if warnings, ok := made["warnings"].([]any); !ok || len(warnings) != 0 {
		t.Fatalf("warnings: %v", made["warnings"])
	}
	for _, key := range []string{"id", "bytes", "elapsed"} {
		if _, ok := made[key]; !ok {
			t.Errorf("the summary has no %s", key)
		}
	}
	if info, err := memory.VerifyBackup(path); err != nil || info.Memories() != 1 {
		t.Fatalf("%+v %v", info, err)
	}

	// One file, under a name of the caller's choosing.
	named := filepath.Join(dir, "named.ahkbak.tar")
	body, _ = json.Marshal(map[string]any{"path": named, "tar": true})
	if status, made := roughCall(t, ts.URL, "POST", "/backup", body); status != 200 || made["path"] != named {
		t.Fatalf("%d %v", status, made)
	}
	if status, again := roughCall(t, ts.URL, "POST", "/backup", body); status != 400 ||
		!strings.Contains(again["error"].(string), "already exists") {
		t.Fatalf("%d %v", status, again)
	}
	// Without a path it goes where backups go.
	status, made = roughCall(t, ts.URL, "POST", "/backup", []byte(`{}`))
	home, _ := os.UserHomeDir()
	if got, _ := made["path"].(string); status != 200 || filepath.Dir(got) != filepath.Join(home, ".ai_houkai", "backups") {
		t.Fatalf("%d %v", status, made)
	}
	if n, _ := store.Count(t.Context()); n != 1 {
		t.Fatalf("a backup changed the store: %d rows", n)
	}
}

// The /backup rows of upstream's rough-input table.
func TestABadBackupRequestIsTheCallersFault(t *testing.T) {
	for _, body := range []string{
		`{"path": " "}`,
		`{"path": "/dev/null/below"}`,
		`{"path": 7}`,
		`{"path": ["a"]}`,
		`{"tar": "maybe"}`,
	} {
		t.Run(body, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			ts, _ := newTestServer(t, roughToken)
			dir := t.TempDir()
			t.Chdir(dir)
			status, answer := roughCall(t, ts.URL, "POST", "/backup", []byte(body))
			if _, ok := answer["error"]; status != 400 || !ok || len(answer) != 1 {
				t.Errorf("status %d, answer %v; want 400 and only an error", status, answer)
			}
			if left, _ := os.ReadDir(dir); len(left) != 0 {
				t.Errorf("files left behind: %v", left)
			}
		})
	}
}

func TestBackupRouteRequiresAToken(t *testing.T) {
	_, store := newTestServer(t, "")
	h := httpserver.New(store, "/p", "test", "").Handler()
	req := httptest.NewRequest("POST", "/backup", strings.NewReader(`{"path":"`+t.TempDir()+`"}`))
	req.RemoteAddr = "127.0.0.1:5555"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 403 {
		t.Fatalf("tokenless POST /backup = %d, want 403 (%s)", rec.Code, rec.Body)
	}
}

// There is no way to restore over HTTP: it replaces the files under the server.
func TestNoRestoreRoute(t *testing.T) {
	ts, _ := newTestServer(t, roughToken)
	for _, path := range []string{"/restore_backup", "/backup/restore"} {
		if status, _ := roughCall(t, ts.URL, "POST", path, []byte(`{}`)); status != 404 && status != 405 {
			t.Errorf("POST %s = %d", path, status)
		}
	}
}
