package httpserver_test

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/httpserver"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// newTestServerWith is newTestServer with the store's configuration changed.
func newTestServerWith(t *testing.T, mod func(*memory.StoreConfig)) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "s")
	backend, err := vector.NewChromem(path, "test", 16)
	if err != nil {
		t.Fatalf("NewChromem: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := memory.DefaultStoreConfig(path, "test")
	mod(&cfg)
	srv := httpserver.New(memory.NewMemoryStore(backend, &stubEmbedder{dim: 16}, cfg), path, "test", "")
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts
}

func TestLinksFromUseOverHTTP(t *testing.T) {
	ts := newTestServerWith(t, func(c *memory.StoreConfig) { c.Corecall = true })
	for _, text := range []string{"memory number 0 about topic 0", "memory number 1 about topic 1", "memory number 2 about topic 2"} {
		rememberHTTP(t, ts.URL, `{"text":"`+text+`"}`)
	}
	for range 3 {
		resp, err := http.Get(ts.URL + "/recall?query=memory&k=3")
		if err != nil || resp.StatusCode != 200 {
			t.Fatalf("recall: %v, %v", resp, err)
		}
		resp.Body.Close()
	}
	status, plan := postObj(t, ts.URL+"/links/suggest", map[string]any{"basis": "corecall"})
	links, _ := plan["links"].([]any)
	if status != 200 || plan["kind"] != "corecall" || plan["recalls"] != 3.0 || len(links) != 3 {
		t.Fatalf("suggest = %d %v", status, plan)
	}
	if first := links[0].(map[string]any); first["count"] != 3.0 || first["weight"] != 1.0 {
		t.Fatalf("link = %v", first)
	}
	if status, few := postObj(t, ts.URL+"/links/suggest", map[string]any{"basis": "corecall", "min_count": 4}); status != 200 || len(few["links"].([]any)) != 0 {
		t.Fatalf("min_count = %d %v", status, few)
	}
	status, res := postObj(t, ts.URL+"/links/apply", map[string]any{"plan": plan})
	if status != 200 || res["applied"] != 3.0 || res["skipped"] != 0.0 {
		t.Fatalf("apply = %d %v", status, res)
	}
	if status, res = postObj(t, ts.URL+"/links/apply", map[string]any{"plan": plan}); status != 200 || res["applied"] != 0.0 || res["skipped"] != 3.0 {
		t.Fatalf("applying twice = %d %v", status, res)
	}
	if status, byName := postObj(t, ts.URL+"/links/suggest", map[string]any{}); status != 200 || byName["kind"] != "autolinks" {
		t.Fatalf("default basis = %d %v", status, byName)
	}
	if status, bad := postObj(t, ts.URL+"/links/suggest", map[string]any{"basis": "vibes"}); status != 400 || !strings.Contains(bad["error"].(string), "basis") {
		t.Fatalf("a bad basis = %d %v", status, bad)
	}
}

func TestRecallPackSurfacesConflictsOverHTTP(t *testing.T) {
	ts := newTestServerWith(t, func(c *memory.StoreConfig) { c.ConflictThreshold = -1 })
	rememberHTTP(t, ts.URL, `{"text":"We deploy on Fridays."}`)
	rememberHTTP(t, ts.URL, `{"text":"We do not deploy on Fridays."}`)
	status, plain := postObj(t, ts.URL+"/recall_pack", map[string]any{"query": "deploy", "touch": false})
	if _, has := plain["conflicts"]; status != 200 || has || strings.Contains(plain["text"].(string), "(conflict)") {
		t.Fatalf("a response says something about conflicts unasked: %d %v", status, plain)
	}
	if _, has := plain["conflicts_noted"]; has {
		t.Fatalf("conflicts_noted unasked: %v", plain)
	}
	status, pack := postObj(t, ts.URL+"/recall_pack", map[string]any{"query": "deploy", "touch": false, "surface_conflicts": true})
	found, _ := pack["conflicts"].([]any)
	if status != 200 || len(found) != 1 || pack["conflicts_noted"] != 1.0 {
		t.Fatalf("pack = %d %v", status, pack)
	}
	c := found[0].(map[string]any)
	if c["reason"] != "negation_diff" || c["a"] == "" || c["b"] == "" || c["a"] == c["b"] {
		t.Fatalf("conflict = %v", c)
	}
	if _, ok := c["similarity"].(float64); !ok {
		t.Fatalf("conflict = %v", c)
	}
	if text := pack["text"].(string); !strings.HasPrefix(text, plain["text"].(string)) || !strings.Contains(text, "contradict each other") {
		t.Fatalf("text = %q", text)
	}
	if len(pack["items"].([]any)) != len(plain["items"].([]any)) {
		t.Fatal("asking about conflicts changed what was packed")
	}
	// auto_context does not offer it.
	status, auto := postObj(t, ts.URL+"/auto_context", map[string]any{"task": "deploy on Fridays", "surface_conflicts": true})
	if _, has := auto["conflicts"]; status != 200 || has {
		t.Fatalf("auto_context = %d %v", status, auto)
	}
}
