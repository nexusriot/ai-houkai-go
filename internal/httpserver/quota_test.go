package httpserver_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func TestAFullStoreOverHTTP(t *testing.T) {
	policy := "reject"
	ts := newTestServerWith(t, func(c *memory.StoreConfig) { c.MaxMemories, c.QuotaPolicy = 3, policy })
	for i := range 3 {
		status, body := post(t, ts.URL+"/memories", map[string]any{"text": fmt.Sprintf("memory %d", i)})
		if _, has := body["evicted"]; status != 201 || has {
			t.Fatalf("write %d: %d %v", i, status, body)
		}
	}
	status, body := post(t, ts.URL+"/memories", map[string]any{"text": "one more"})
	if status != 507 || body["code"] != "quota_exceeded" || body["used"] != 3.0 || body["max"] != 3.0 ||
		body["error"] != "collection 'test' holds 3 memories of at most 3; there is no room for 1 more" {
		t.Errorf("a write to a full store: %d %v", status, body)
	}
	if len(body) != 4 {
		t.Errorf("the refusal carries %v", body)
	}
	if status, body := post(t, ts.URL+"/memories/batch", map[string]any{"items": []any{map[string]any{"text": "x"}}}); status != 507 {
		t.Errorf("a batch to a full store: %d %v", status, body)
	}
	resp, err := http.Get(ts.URL + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var stats map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&stats); err != nil {
		t.Fatal(err)
	}
	quota, _ := stats["quota"].(map[string]any)
	if quota["pct"] != 100.0 || quota["policy"] != "reject" || quota["rejected_total"] != 2.0 {
		t.Errorf("stats.quota = %v", stats["quota"])
	}
	if links, _ := stats["links"].(map[string]any); links["indexed"] != true {
		t.Errorf("stats.links = %v", stats["links"])
	}
}

func TestAWriteSaysWhatItEvictedOverHTTP(t *testing.T) {
	ts := newTestServerWith(t, func(c *memory.StoreConfig) { c.MaxMemories, c.QuotaPolicy = 3, "lru" })
	for i := range 3 {
		post(t, ts.URL+"/memories", map[string]any{"text": fmt.Sprintf("memory %d", i)})
	}
	status, body := post(t, ts.URL+"/memories", map[string]any{"text": "one more"})
	if status != 201 || body["evicted"] != 2.0 {
		t.Errorf("a write that made room: %d %v", status, body)
	}
	status, body = post(t, ts.URL+"/memories/batch", map[string]any{"items": []any{
		map[string]any{"text": "a"}, map[string]any{"text": "b"}}})
	if status != 201 || body["evicted"] != 2.0 {
		t.Errorf("a batch that made room: %d %v", status, body["evicted"])
	}
	// Without a cap nothing is counted and nothing is said.
	plain := newTestServerWith(t, func(*memory.StoreConfig) {})
	_, body = post(t, plain.URL+"/memories", map[string]any{"text": "one"})
	if _, has := body["evicted"]; has {
		t.Errorf("a store without a cap reports evictions: %v", body)
	}
	resp, err := http.Get(plain.URL + "/stats")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var stats map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&stats)
	if _, has := stats["quota"]; has {
		t.Errorf("stats of a store without a cap: %v", stats["quota"])
	}
}
