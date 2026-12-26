package mcpserver

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/capabilities"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func TestBackupTool(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	store := newJournaledStore(t)
	s := New(store, store.Config().Path, "test")
	callToolObject(t, s, "remember", map[string]any{"text": "first"})
	dir := filepath.Join(t.TempDir(), "backups")
	made := callToolObject(t, s, "backup", map[string]any{"path": dir})
	path, _ := made["path"].(string)
	if made["ok"] != true || !strings.HasSuffix(path, ".ahkbak") || made["quiesced"] != true {
		t.Fatalf("%v", made)
	}
	collections, _ := made["collections"].([]any)
	if first, _ := collections[0].(map[string]any); len(collections) != 1 || first["count"] != 1.0 {
		t.Fatalf("%v", made)
	}
	if info, err := memory.VerifyBackup(path); err != nil || info.Memories() != 1 {
		t.Fatalf("%+v %v", info, err)
	}
	named := filepath.Join(dir, "x.ahkbak.tar")
	if made := callToolObject(t, s, "backup", map[string]any{"path": named, "tar": true}); made["path"] != named {
		t.Fatalf("%v", made)
	}
	again := callToolObject(t, s, "backup", map[string]any{"path": named, "tar": true})
	if msg, _ := again["error"].(string); again["ok"] != false || !strings.Contains(msg, "already exists") {
		t.Fatalf("%v", again)
	}
	// Without a path it goes where backups go.
	byDefault := callToolObject(t, s, "backup", map[string]any{})
	if got, _ := byDefault["path"].(string); byDefault["ok"] != true || !strings.Contains(got, filepath.Join(".ai_houkai", "backups")) {
		t.Fatalf("%v", byDefault)
	}
}

func TestBackupIsMaintenanceOfTheFullProfileAndThereIsNoRestoreTool(t *testing.T) {
	store := newTestStore(t)
	tools := listTools(t, store)
	tool, ok := tools["backup"]
	if !ok {
		t.Fatal("not offered")
	}
	if tool.Annotations.ReadOnlyHint == nil || *tool.Annotations.ReadOnlyHint {
		t.Errorf("readOnlyHint = %v", tool.Annotations.ReadOnlyHint)
	}
	c, ok := capabilities.For("backup")
	if !ok || c.Class != "maintenance" || !c.Filesystem {
		t.Fatalf("%+v", c)
	}
	// "restore" brings back a superseded memory; a backup is restored by the
	// CLI only, with the server stopped.
	for name := range tools {
		if strings.Contains(name, "restore") && name != "restore" && name != "trash_restore" {
			t.Errorf("a tool that restores a backup: %s", name)
		}
	}
}
