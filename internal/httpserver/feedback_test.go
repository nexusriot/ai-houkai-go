package httpserver_test

import (
	"reflect"
	"testing"
)

func TestFeedbackRoute(t *testing.T) {
	ts, _ := newTestServer(t, "")
	id := rememberHTTP(t, ts.URL, `{"text":"asked about"}`)

	resp := postJSON(t, ts.URL, "/feedback", `{"ids":["`+id+`"],"signal":"helpful"}`)
	want := map[string]any{"rated": []any{map[string]any{"id": id, "utility": 0.6667}}, "unknown": []any{}}
	if body := decode(t, resp); resp.StatusCode != 200 || !reflect.DeepEqual(body, want) {
		t.Fatalf("feedback = %d %v", resp.StatusCode, body)
	}
	for name, payload := range map[string]string{
		"one string": `{"ids":"` + id + `","signal":"helpful"}`,
		"not ids":    `{"ids":["` + id + `",7],"signal":"helpful"}`,
		"no ids":     `{"signal":"helpful"}`,
		"signal":     `{"ids":["` + id + `"],"signal":"meh"}`,
		"no signal":  `{"ids":["` + id + `"]}`,
	} {
		resp := postJSON(t, ts.URL, "/feedback", payload)
		if body := decode(t, resp); resp.StatusCode != 400 {
			t.Errorf("%s: %d %v", name, resp.StatusCode, body)
		}
	}

	resp = postJSON(t, ts.URL, "/feedback", `{"ids":["`+id+`","nobody"],"signal":"wrong","weight":0.5,"query":"what was asked"}`)
	body := decode(t, resp)
	if unknown, _ := body["unknown"].([]any); resp.StatusCode != 200 || len(unknown) != 1 || body["hint"] == nil {
		t.Fatalf("wrong = %d %v", resp.StatusCode, body)
	}

	resp = postJSON(t, ts.URL, "/recall", `{"query":"asked","utility_weight":0.05}`)
	if resp.StatusCode != 200 {
		t.Errorf("recall with utility_weight = %d", resp.StatusCode)
	}
	resp.Body.Close()
	resp = postJSON(t, ts.URL, "/auto_context", `{"task":"asked about","utility_weight":0.05}`)
	if resp.StatusCode != 200 {
		t.Errorf("auto_context with utility_weight = %d", resp.StatusCode)
	}
	resp.Body.Close()

	stats := decode(t, doJSON(t, "GET", ts.URL, "/stats", ""))
	if fb, _ := stats["feedback"].(map[string]any); fb["rated"] != 1.0 {
		t.Errorf("stats feedback = %v", stats["feedback"])
	}
	got := decode(t, doJSON(t, "GET", ts.URL, "/memories/"+id, ""))
	if _, has := got["utility"].(float64); !has {
		t.Errorf("a memory is shown without its utility: %v", got)
	}
}
