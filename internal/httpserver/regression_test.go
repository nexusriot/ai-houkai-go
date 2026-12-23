package httpserver_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func statusOf(t *testing.T, method, url, path, body string) (int, map[string]any) {
	t.Helper()
	resp := doJSON(t, method, url, path, body)
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

// A value of the wrong type used to be read as absent, so the request ran with
// a wider meaning than the client gave it.
func TestMistypedFieldsAreRefused(t *testing.T) {
	ts, store := newTestServer(t, "")
	m, _, _, err := store.Remember(context.Background(), "alpha note", memory.RememberOpts{Tags: []string{"keep"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ method, path, body string }{
		{"POST", "/memories", `{"text":"x","importance":"high"}`},
		{"POST", "/memories", `{"text":"x","importance":"NaN"}`},
		{"POST", "/memories", `{"text":"x","type":5}`},
		{"POST", "/memories", `{"text":"x","pinned":"maybe"}`},
		{"PATCH", "/memories/" + m.ID, `{"importance":"Inf"}`},
		{"POST", "/recall", `{"query":"alpha","tag":7}`},
		{"POST", "/recall", `{"query":"alpha","expand":true}`},
		{"POST", "/recall", `{"query":"alpha","expand":{"depth":"far"}}`},
		{"POST", "/recall_pack", `{"query":"alpha","header":3}`},
		{"POST", "/recall_pack", `{"query":"alpha","touch":"perhaps"}`},
	} {
		if code, out := statusOf(t, c.method, ts.URL, c.path, c.body); code != http.StatusBadRequest {
			t.Errorf("%s %s %s = %d %v, want 400", c.method, c.path, c.body, code, out)
		}
	}
	if n, _ := store.Count(context.Background()); n != 1 {
		t.Errorf("%d memories, want the first one only", n)
	}
}

func TestMissingMemoryIsNotFound(t *testing.T) {
	ts, store := newTestServer(t, "")
	m, _, _, _ := store.Remember(context.Background(), "alpha", memory.RememberOpts{})
	gone := "00000000-0000-0000-0000-000000000000"
	for _, c := range []struct{ method, path, body string }{
		{"PATCH", "/memories/" + gone, `{"text":"new"}`},
		{"POST", "/links", `{"src_id":"` + m.ID + `","dst_id":"` + gone + `"}`},
	} {
		if code, out := statusOf(t, c.method, ts.URL, c.path, c.body); code != http.StatusNotFound {
			t.Errorf("%s %s = %d %v, want 404", c.method, c.path, code, out)
		}
	}
}

func TestRecallPackCanLeaveAccessAlone(t *testing.T) {
	ts, store := newTestServer(t, "")
	ctx := context.Background()
	m, _, _, _ := store.Remember(ctx, "alpha note", memory.RememberOpts{})
	for _, c := range []struct {
		touch string
		want  int
	}{{"false", 0}, {"true", 1}} {
		code, _ := statusOf(t, "POST", ts.URL, "/recall_pack", `{"query":"alpha note","touch":`+c.touch+`}`)
		got, err := store.GetByID(ctx, m.ID)
		if code != 200 || err != nil || got.AccessCount != c.want {
			t.Errorf("touch=%s: status %d, access count %d (%v), want %d", c.touch, code, got.AccessCount, err, c.want)
		}
	}
}

func TestAutoContextTakesAHeader(t *testing.T) {
	ts, store := newTestServer(t, "")
	store.Remember(context.Background(), "alpha note", memory.RememberOpts{})
	_, out := statusOf(t, "POST", ts.URL, "/auto_context", `{"task":"alpha note","header":"### Mine"}`)
	if text, _ := out["text"].(string); !strings.HasPrefix(text, "### Mine\n") {
		t.Errorf("text = %q", text)
	}
}
