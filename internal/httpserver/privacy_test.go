package httpserver_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

const pvEmail = "zq.canary+77@example.org"

func TestPrivacyScanRoute(t *testing.T) {
	ts := newTestServerWith(t, func(*memory.StoreConfig) {})
	id := rememberHTTP(t, ts.URL, `{"text":"mail `+pvEmail+`"}`)
	rememberHTTP(t, ts.URL, `{"text":"card 4111 1111 1111 1111"}`)
	rememberHTTP(t, ts.URL, `{"text":"nothing personal"}`)

	status, report := getObj(t, ts.URL+"/privacy/scan?limit=5")
	if status != 200 || report["scanned"] != 3.0 || report["with_pii"] != 2.0 || report["mode"] != "off" {
		t.Fatalf("%d %v", status, report)
	}
	body, _ := json.Marshal(report)
	if strings.Contains(string(body), pvEmail) || !strings.Contains(string(body), id) {
		t.Errorf("ids and kinds, never a value: %s", body)
	}
	if byKind, _ := report["by_kind"].(map[string]any); byKind["email"] != 1.0 || byKind["card"] != 1.0 {
		t.Errorf("by_kind = %v", report["by_kind"])
	}
	// As in the Python port: no number is the default, below zero is zero.
	for query, want := range map[string]int{"": 2, "?limit=1": 1, "?limit=x": 2, "?limit=-3": 0, "?limit=0": 0} {
		status, report := getObj(t, ts.URL+"/privacy/scan"+query)
		listed, _ := report["memories"].([]any)
		if status != 200 || len(listed) != want || report["truncated"] != (want < 2) {
			t.Errorf("%q: %d %v", query, status, report)
		}
	}
}

func TestARedactingServerKeepsPlaceholders(t *testing.T) {
	ts := newTestServerWith(t, func(c *memory.StoreConfig) { c.Privacy = "redact" })
	rememberHTTP(t, ts.URL, `{"text":"mail `+pvEmail+`"}`)
	status, listed := getObj(t, ts.URL+"/privacy/scan")
	if status != 200 || listed["with_pii"] != 0.0 || listed["scanned"] != 1.0 || listed["mode"] != "redact" {
		t.Errorf("%d %v", status, listed)
	}
}
