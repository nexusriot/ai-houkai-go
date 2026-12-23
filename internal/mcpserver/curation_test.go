package mcpserver

import (
	"path/filepath"
	"testing"
)

func TestTagTools(t *testing.T) {
	s := New(newTestStore(t), "/p", "test")
	callTool(t, s, "remember", map[string]any{"text": "first note", "tags": []string{"infra", "a"}})
	callTool(t, s, "remember", map[string]any{"text": "second note", "tags": []string{"b"}})
	for _, step := range []struct {
		tool    string
		args    map[string]any
		changed float64
	}{
		{"rename_tag", map[string]any{"old": "infra", "new": "ops"}, 1},
		{"merge_tags", map[string]any{"sources": []string{"a", "b"}, "into": "c"}, 2},
		{"delete_tag", map[string]any{"tag": "ops"}, 1},
	} {
		if got := callTool(t, s, step.tool, step.args); got["changed"] != step.changed {
			t.Errorf("%s = %v, want %v changed", step.tool, got, step.changed)
		}
	}
	if left := callToolArray(t, s, "list_tags", nil); len(left) != 1 || left[0]["tag"] != "c" {
		t.Errorf("tags = %v", left)
	}
	if got := callTool(t, s, "rename_tag", map[string]any{"old": "c", "new": "x,y"}); got["ok"] != false {
		t.Errorf("a comma in a tag = %v", got)
	}
}

func TestTrashTools(t *testing.T) {
	s := New(newTestStore(t), "/p", "test")
	id := callTool(t, s, "remember", map[string]any{"text": "throw me away"})["id"]
	one := map[string]any{"memory_id": id}
	if got := callTool(t, s, "trash", one); got["trashed"] != true {
		t.Fatalf("trash = %v", got)
	}
	if got := callToolArray(t, s, "trash_list", nil); len(got) != 1 || got[0]["text"] != "throw me away" {
		t.Errorf("trash_list = %v", got)
	}
	if got := callTool(t, s, "trash_restore", one); got["restored"] != true {
		t.Errorf("trash_restore = %v", got)
	}
	if got := callTool(t, s, "trash_restore", one); got["restored"] != false {
		t.Errorf("restoring twice = %v", got)
	}
	callTool(t, s, "trash", one)
	if got := callTool(t, s, "trash_purge", map[string]any{"memory_id": id, "older_than_days": 1}); got["error"] == nil {
		t.Errorf("purge by id and by age = %v", got)
	}
	if got := callTool(t, s, "trash_purge", map[string]any{"older_than_days": 1}); got["purged"] != 0.0 {
		t.Errorf("purging what is a day old = %v", got)
	}
	if got := callTool(t, s, "trash_purge", one); got["purged"] != 1.0 {
		t.Errorf("trash_purge = %v", got)
	}
}

func TestGraphAndMergeTools(t *testing.T) {
	s := New(newJournaledStore(t), "/p", "test")
	add := func(text string) string {
		return callTool(t, s, "remember", map[string]any{"text": text})["id"].(string)
	}
	a, b, c := add("alpha text"), add("beta text"), add("gamma text")
	callTool(t, s, "link", map[string]any{"src_id": a, "dst_id": b, "rel": "related"})
	callTool(t, s, "link", map[string]any{"src_id": c, "dst_id": b, "rel": "related"})
	path := map[string]any{"from_id": a, "to_id": c}
	if got := callTool(t, s, "find_path", path); got["found"] != true || got["length"] != 2.0 {
		t.Errorf("find_path = %v", got)
	}
	if got := callToolArray(t, s, "neighbors", map[string]any{"memory_id": b, "direction": "both"}); len(got) != 2 {
		t.Errorf("neighbors = %v", got)
	}
	callTool(t, s, "unlink", map[string]any{"src_id": c, "dst_id": b})
	if got := callTool(t, s, "find_path", path); got["found"] != false {
		t.Errorf("find_path after unlinking = %v", got)
	}
	callTool(t, s, "edit", map[string]any{"memory_id": a, "text": "alpha, edited"})
	if got := callToolArray(t, s, "versions", map[string]any{"memory_id": a}); len(got) != 1 {
		t.Errorf("versions = %v", got)
	}
	merge := map[string]any{"target_id": a, "other_id": b}
	if got := callTool(t, s, "merge", merge); got["ok"] != true || got["id"] != a {
		t.Errorf("merge = %v", got)
	}
	if got := callTool(t, s, "merge", merge); got["not_found"] != true {
		t.Errorf("merging what is gone = %v", got)
	}
	if got := callToolArray(t, s, "list_recent", map[string]any{"limit": 1}); len(got) != 1 {
		t.Errorf("list_recent = %v", got)
	}
	if got := callToolArray(t, s, "journal_tail", map[string]any{"n": 3}); len(got) != 3 {
		t.Errorf("journal_tail = %v", got)
	}
}

func TestArchiveTools(t *testing.T) {
	s := New(newTestStore(t), "/p", "test")
	id := callTool(t, s, "remember", map[string]any{"text": "carry me over"})["id"]
	path := filepath.Join(t.TempDir(), "x.ahkai")
	if got := callTool(t, s, "export", map[string]any{"path": path}); got["error"] != nil {
		t.Fatalf("export = %v", got)
	}
	other := New(newTestStore(t), "/p", "test")
	if got := callTool(t, other, "import", map[string]any{"path": path}); got["imported"] != 1.0 {
		t.Errorf("import = %v", got)
	}
	if got := callTool(t, other, "get", map[string]any{"memory_id": id}); got["text"] != "carry me over" {
		t.Errorf("get = %v", got)
	}
	if got := callTool(t, other, "forget", map[string]any{"memory_id": id}); got["deleted"] != true {
		t.Errorf("forget = %v", got)
	}
}
