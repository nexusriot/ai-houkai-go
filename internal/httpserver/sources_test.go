package httpserver_test

import (
	"net/http"
	"testing"
)

func TestReadOnlyRefusesWrites(t *testing.T) {
	ts, store := newTestServer(t, "")
	store.EnterReadOnly()
	for _, r := range []struct{ method, path string }{
		{"POST", "/memories"}, {"DELETE", "/memories/abc"}, {"DELETE", "/tags/x"},
		{"POST", "/facts"}, {"POST", "/ingest"}, {"POST", "/checkpoint"}, {"POST", "/undo"},
	} {
		resp := doJSON(t, r.method, ts.URL, r.path, "{}")
		if body := decode(t, resp); resp.StatusCode != http.StatusForbidden || body["code"] != "read_only" {
			t.Errorf("%s %s = %d %v, want 403 read_only", r.method, r.path, resp.StatusCode, body)
		}
	}
	for _, path := range []string{"/health", "/recall?query=x", "/facts?subject=x", "/wakeup", "/sources"} {
		if code, body := getObj(t, ts.URL+path); code != http.StatusOK {
			t.Errorf("GET %s = %d %v", path, code, body)
		}
	}
}

func TestFactRoutes(t *testing.T) {
	ts, _ := newTestServer(t, "")
	fact := func(object string) map[string]any {
		return map[string]any{"subject": "api", "predicate": "status", "object": object}
	}
	for _, step := range []struct{ object, action string }{
		{"green", "created"}, {"green", "unchanged"}, {"red", "superseded"},
	} {
		if _, got := postObj(t, ts.URL+"/facts", fact(step.object)); got["action"] != step.action {
			t.Errorf("%s: %v, want %s", step.object, got, step.action)
		}
	}
	if _, got := getObj(t, ts.URL+"/facts?subject=api&include_history=true"); len(got["historical"].([]any)) != 1 {
		t.Errorf("history = %v", got)
	}
	bad := fact("x")
	bad["single_valued"] = "no"
	if code, _ := postObj(t, ts.URL+"/facts", bad); code != http.StatusBadRequest {
		t.Errorf("single_valued as text = %d, want 400", code)
	}
	if code, _ := getObj(t, ts.URL+"/facts/timeline"); code != http.StatusBadRequest {
		t.Errorf("timeline without a subject = %d, want 400", code)
	}
	if _, got := postObj(t, ts.URL+"/facts/retract", map[string]any{"subject": "api", "predicate": "status"}); got["retracted"] != 1.0 {
		t.Errorf("retract = %v", got)
	}
}

func TestDiaryRouteIsIdempotent(t *testing.T) {
	ts, _ := newTestServer(t, "")
	entry := map[string]any{"agent": "me", "entry": "done", "idempotency_key": "k"}
	_, first := postObj(t, ts.URL+"/diary", entry)
	_, second := postObj(t, ts.URL+"/diary", entry)
	if first["stored"] != true || second["stored"] != false || first["id"] != second["id"] {
		t.Errorf("first %v, second %v", first, second)
	}
	if _, got := getObj(t, ts.URL+"/diary?agent=me"); len(got["entries"].([]any)) != 1 {
		t.Errorf("entries = %v", got)
	}
}

func TestSourceRoutes(t *testing.T) {
	ts, _ := newTestServer(t, "")
	doc := map[string]any{"text": "A paragraph long enough to be kept as a chunk.", "source": "text:a"}
	if _, got := postObj(t, ts.URL+"/ingest", doc); got["added"] != 1.0 {
		t.Fatalf("ingest = %v", got)
	}
	if _, got := getObj(t, ts.URL+"/sources"); len(got["sources"].([]any)) != 1 {
		t.Errorf("sources = %v", got)
	}
	if _, got := postObj(t, ts.URL+"/sources/forget", map[string]any{"source": "text:a"}); got["would_remove"] != 1.0 {
		t.Errorf("a dry run is the default; got %v", got)
	}
}

func TestStaleLinkPlanIsAConflict(t *testing.T) {
	ts, _ := newTestServer(t, "")
	_, plan := postObj(t, ts.URL+"/links/suggest", map[string]any{})
	if code, got := postObj(t, ts.URL+"/links/apply", map[string]any{"plan": plan}); code != http.StatusOK {
		t.Errorf("a fresh plan = %d %v", code, got)
	}
	plan["fingerprint"] = "other"
	if code, _ := postObj(t, ts.URL+"/links/apply", map[string]any{"plan": plan}); code != http.StatusConflict {
		t.Errorf("a stale plan = %d, want 409", code)
	}
}

func TestFencedPack(t *testing.T) {
	ts, _ := newTestServer(t, "")
	postObj(t, ts.URL+"/memories", map[string]any{"text": "redis holds the sessions"})
	_, got := postObj(t, ts.URL+"/recall_pack", map[string]any{"query": "redis", "fence": true})
	if got["fenced"] != true {
		t.Errorf("pack = %v", got)
	}
}
