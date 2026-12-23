package httpserver_test

import (
	"net/http"
	"testing"
)

func names(list any, key string) []string {
	var out []string
	items, _ := list.([]any)
	for _, it := range items {
		s, _ := it.(map[string]any)[key].(string)
		out = append(out, s)
	}
	return out
}

func TestTagRoutes(t *testing.T) {
	ts, _ := newTestServer(t, "")
	for text, tags := range map[string][]string{"one": {"infra", "a"}, "two": {"infra"}, "three": {"b"}} {
		postObj(t, ts.URL+"/memories", map[string]any{"text": "note " + text, "tags": tags})
	}
	if _, got := postObj(t, ts.URL+"/tags/rename", map[string]any{"old": "infra", "new": "ops"}); got["changed"] != 2.0 {
		t.Errorf("rename = %v", got)
	}
	if _, got := postObj(t, ts.URL+"/tags/merge", map[string]any{"sources": []string{"a", "b"}, "into": "c"}); got["changed"] != 2.0 {
		t.Errorf("merge = %v", got)
	}
	resp := doJSON(t, "DELETE", ts.URL, "/tags/ops", "")
	if got := decode(t, resp); resp.StatusCode != 200 || got["changed"] != 2.0 {
		t.Errorf("delete = %d %v", resp.StatusCode, got)
	}
	code, got := getObj(t, ts.URL+"/tags")
	if left := names(got["tags"], "tag"); code != 200 || len(left) != 1 || left[0] != "c" {
		t.Errorf("tags = %d %v", code, got)
	}
	if code, _ := postObj(t, ts.URL+"/tags/rename", map[string]any{"old": "c"}); code != http.StatusBadRequest {
		t.Errorf("rename without a new name = %d", code)
	}
}

func TestTrashRoutes(t *testing.T) {
	ts, _ := newTestServer(t, "")
	id := remember(t, ts.URL, "throw me away")
	if code, got := postObj(t, ts.URL+"/trash", map[string]any{"memory_id": id}); code != 200 || got["trashed"] != true {
		t.Fatalf("trash = %d %v", code, got)
	}
	if code, _ := getObj(t, ts.URL+"/memories/"+id); code != http.StatusNotFound {
		t.Errorf("a trashed memory answers %d", code)
	}
	if _, got := getObj(t, ts.URL+"/trash"); len(names(got["trash"], "memory_id"))+len(names(got["entries"], "memory_id")) != 1 {
		t.Errorf("GET /trash = %v", got)
	}
	if code, got := postObj(t, ts.URL+"/trash/restore", map[string]any{"memory_id": id}); code != 200 || got["id"] != id {
		t.Errorf("restore = %d %v", code, got)
	}
	if code, _ := postObj(t, ts.URL+"/trash/restore", map[string]any{"memory_id": id}); code != http.StatusNotFound {
		t.Errorf("restoring twice = %d, want 404", code)
	}
	postObj(t, ts.URL+"/trash", map[string]any{"memory_id": id})
	if code, _ := postObj(t, ts.URL+"/trash/purge", map[string]any{"memory_id": id, "older_than_days": 1}); code != http.StatusBadRequest {
		t.Errorf("purge by id and by age = %d, want 400", code)
	}
	if _, got := postObj(t, ts.URL+"/trash/purge", map[string]any{"older_than_days": 1}); got["purged"] != 0.0 {
		t.Errorf("purging what is a day old = %v", got)
	}
	if _, got := postObj(t, ts.URL+"/trash/purge", map[string]any{}); got["purged"] != 1.0 {
		t.Errorf("purge = %v", got)
	}
}

func TestPathMergeAndVersionsRoutes(t *testing.T) {
	ts, _, _ := newJournaledServer(t)
	a, b, c := remember(t, ts.URL, "alpha text"), remember(t, ts.URL, "beta text"), remember(t, ts.URL, "gamma text")
	postObj(t, ts.URL+"/links", map[string]any{"src_id": a, "dst_id": b, "rel": "related"})
	postObj(t, ts.URL+"/links", map[string]any{"src_id": c, "dst_id": b, "rel": "related"})
	if _, got := postObj(t, ts.URL+"/find_path", map[string]any{"from_id": a, "to_id": c}); got["found"] != true || got["length"] != 2.0 {
		t.Errorf("path = %v", got)
	}
	if _, got := postObj(t, ts.URL+"/find_path", map[string]any{"from_id": a, "to_id": c, "max_depth": 1}); got["found"] != false {
		t.Errorf("path within one hop = %v", got)
	}
	patch(t, ts.URL+"/memories/"+a, map[string]any{"text": "alpha, edited"})
	if _, got := getObj(t, ts.URL+"/memories/"+a+"/versions"); len(names(got["versions"], "text")) != 1 {
		t.Errorf("versions = %v", got)
	}
	if code, got := postObj(t, ts.URL+"/merge", map[string]any{"target_id": a, "other_id": b}); code != 200 || got["id"] != a {
		t.Errorf("merge = %d %v", code, got)
	}
	if code, _ := postObj(t, ts.URL+"/merge", map[string]any{"target_id": a, "other_id": b}); code != http.StatusNotFound {
		t.Errorf("merging what is gone = %d, want 404", code)
	}
}

func TestCheckpointAndSpoolRoutes(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ts, _ := newTestServer(t, "")
	code, got := postObj(t, ts.URL+"/checkpoint", map[string]any{
		"items": []any{map[string]any{"text": "a lesson"}, map[string]any{"nope": 1}},
		"diary": map[string]any{"agent": "me", "entry": "done"}})
	if errs, _ := got["errors"].([]any); code != 200 || got["added"] != 1.0 || len(errs) != 1 || got["diary_id"] == nil {
		t.Errorf("checkpoint = %d %v", code, got)
	}
	if code, _ := postObj(t, ts.URL+"/checkpoint", map[string]any{"items": 3}); code != http.StatusBadRequest {
		t.Errorf("items as a number = %d, want 400", code)
	}
	if _, got := getObj(t, ts.URL+"/spool"); got["pending"] != 0.0 {
		t.Errorf("spool = %v", got)
	}
}
