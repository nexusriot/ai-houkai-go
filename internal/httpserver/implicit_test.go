package httpserver_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func TestRoutesTellTheStoreWhatWasUsed(t *testing.T) {
	ts := newTestServerWith(t, func(c *memory.StoreConfig) { c.ImplicitFeedback = true })
	var ids []string
	for _, text := range []string{"the deploy runbook", "the rollback steps", "an old runbook", "a stale note"} {
		ids = append(ids, rememberHTTP(t, ts.URL, `{"text":"`+text+`"}`))
	}
	utility := func(id string) float64 {
		t.Helper()
		u, _ := decode(t, doJSON(t, "GET", ts.URL, "/memories/"+id, ""))["utility"].(float64)
		return u
	}
	if u := utility(ids[1]); u != 0.5 {
		t.Fatalf("utility before any recall = %v", u)
	}
	postJSON(t, ts.URL, "/recall", `{"query":"deploy runbook rollback steps","k":4,"touch":false}`).Body.Close()
	if utility(ids[0]); utility(ids[0]) != 0.5 {
		t.Fatal("a silent read is taken for an agent at work")
	}
	resp := postJSON(t, ts.URL, "/recall", `{"query":"deploy runbook rollback steps","k":4}`)
	if resp.StatusCode != 200 {
		t.Fatalf("recall = %d", resp.StatusCode)
	}
	resp.Body.Close()

	// Opened: the answer shows the memory as it was read, the next one the credit.
	if first, second := utility(ids[0]), utility(ids[0]); first != 0.5 || second != 0.5556 {
		t.Errorf("opened: %v then %v", first, second)
	}
	postJSON(t, ts.URL, "/links", `{"src_id":"`+ids[0]+`","dst_id":"`+ids[1]+`"}`).Body.Close()
	postJSON(t, ts.URL, "/supersede", `{"old_id":"`+ids[2]+`","new_id":"`+ids[0]+`"}`).Body.Close()
	// ids[0] was credited by the opening already; the link credits ids[1].
	if u := utility(ids[1]); u != 0.6 {
		t.Errorf("linked: utility = %v", u)
	}
	if u := utility(ids[2]); u != 0.4 {
		t.Errorf("superseded: utility = %v", u)
	}
	req, _ := http.NewRequest("DELETE", ts.URL+"/memories/"+ids[3], nil)
	if resp, err := http.DefaultClient.Do(req); err != nil || resp.StatusCode != 200 {
		t.Fatalf("forget: %v", err)
	}
	// Forgotten: said before the memory goes, so the copy that can come back carries it.
	history := decode(t, doJSON(t, "GET", ts.URL, "/journal?op=feedback", ""))
	entries, _ := history["entries"].([]any)
	said := false
	for _, e := range entries {
		entry, _ := e.(map[string]any)
		meta, _ := entry["meta"].(map[string]any)
		said = said || (entry["op"] == "feedback" && meta["via"] == "implicit:forgotten" && entry["actor"] == "implicit")
	}
	if !said {
		t.Errorf("journal = %v", history)
	}
}

// A request made within a scope is noted against that scope: what alice was
// shown and opened is credited, and the same opening by somebody who was not
// shown it is not.
func TestAScopedRequestIsNotedWithinItsScope(t *testing.T) {
	ts := newTestServerWith(t, func(c *memory.StoreConfig) { c.ImplicitFeedback = true })
	status, text := scopedCall(t, "POST", ts.URL+"/memories", map[string]any{"text": "alice keeps the deploy runbook"}, asAlice...)
	if status != 201 {
		t.Fatalf("remember = %d %s", status, text)
	}
	var stored map[string]any
	if err := json.Unmarshal([]byte(text), &stored); err != nil {
		t.Fatal(err)
	}
	id, _ := stored["id"].(string)
	utility := func(headers ...string) float64 {
		t.Helper()
		status, text := scopedCall(t, "GET", ts.URL+"/memories/"+id, nil, headers...)
		if status != 200 {
			t.Fatalf("get = %d %s", status, text)
		}
		var got map[string]any
		_ = json.Unmarshal([]byte(text), &got)
		u, _ := got["utility"].(float64)
		return u
	}
	if status, text := scopedCall(t, "POST", ts.URL+"/recall", map[string]any{"query": "deploy runbook", "k": 1}, asAlice...); status != 200 ||
		!strings.Contains(text, id) {
		t.Fatalf("recall = %d %s", status, text)
	}
	// Opened by a caller in no scope, who was shown nothing.
	if first, second := utility(), utility(); first != 0.5 || second != 0.5 {
		t.Errorf("an opening outside the scope was credited: %v then %v", first, second)
	}
	if first, second := utility(asAlice...), utility(asAlice...); first != 0.5 || second != 0.5556 {
		t.Errorf("alice's opening: %v then %v, want 0.5 then 0.5556", first, second)
	}
	status, text = scopedCall(t, "GET", ts.URL+"/journal?op=feedback", nil)
	if status != 200 || !strings.Contains(text, `"owner_id":"alice"`) || !strings.Contains(text, "implicit:opened") {
		t.Errorf("the drawn feedback does not name alice's scope: %d %s", status, text)
	}
}
