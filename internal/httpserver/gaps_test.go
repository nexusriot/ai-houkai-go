package httpserver_test

import (
	"reflect"
	"testing"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

const gapQuestion = "where does the staging cluster run"

func TestGapRoutes(t *testing.T) {
	ts, _ := newTestServer(t, "")
	resp := postJSON(t, ts.URL, "/gaps", `{"question":"`+gapQuestion+`","tags":["infra"]}`)
	gap := decode(t, resp)
	if resp.StatusCode != 201 || gap["new"] != true || !reflect.DeepEqual(gap["tags"], []any{"infra"}) || gap["status"] != "open" {
		t.Fatalf("POST /gaps = %d %v", resp.StatusCode, gap)
	}
	id, _ := gap["id"].(string)
	resp = postJSON(t, ts.URL, "/gaps", `{"question":"`+gapQuestion+`"}`)
	if again := decode(t, resp); resp.StatusCode != 200 || again["new"] != false || again["asked"] != 2.0 {
		t.Errorf("asked again = %d %v", resp.StatusCode, again)
	}
	for path, payload := range map[string]string{
		"/gaps":                      `{}`,
		"/gaps/" + id + "/resolve":   `{}`,
		"/gaps/" + id + "/resolve#2": `{"answer_id":"` + id + `"}`,
	} {
		resp := postJSON(t, ts.URL, path, payload)
		if body := decode(t, resp); resp.StatusCode != 400 {
			t.Errorf("POST %s %s = %d %v", path, payload, resp.StatusCode, body)
		}
	}
	resp = postJSON(t, ts.URL, "/gaps/"+id+"/resolve", `{"answer_id":"nobody"}`)
	if body := decode(t, resp); resp.StatusCode != 404 || body["error"] != "answer_id 'nobody' not found" {
		t.Errorf("an unknown answer = %d %v", resp.StatusCode, body)
	}
	resp = postJSON(t, ts.URL, "/gaps/nobody/resolve", `{"answer_id":"`+id+`"}`)
	if body := decode(t, resp); resp.StatusCode != 404 || body["error"] != "no gap 'nobody'" {
		t.Errorf("an unknown gap = %d %v", resp.StatusCode, body)
	}
	resp = doJSON(t, "GET", ts.URL, "/gaps?status=closed", "")
	if body := decode(t, resp); resp.StatusCode != 400 {
		t.Errorf("status closed = %d %v", resp.StatusCode, body)
	}

	listed := decode(t, doJSON(t, "GET", ts.URL, "/gaps", ""))
	gaps, _ := listed["gaps"].([]any)
	if first, _ := gaps[0].(map[string]any); len(gaps) != 1 || first["id"] != id || listed["open"] != 1.0 ||
		listed["threshold"] != nil || listed["auto_resolve"] != false {
		t.Fatalf("GET /gaps = %v", listed)
	}
	answer := rememberHTTP(t, ts.URL, `{"text":"it runs in Frankfurt"}`)
	resp = postJSON(t, ts.URL, "/gaps/"+id+"/resolve", `{"answer_id":"`+answer+`"}`)
	if closed := decode(t, resp); resp.StatusCode != 200 || closed["answered_by"] != answer || closed["resolved_at"] == nil {
		t.Fatalf("resolve = %d %v", resp.StatusCode, closed)
	}
	done := decode(t, doJSON(t, "GET", ts.URL, "/gaps?status=resolved&limit=5", ""))
	if left, _ := done["gaps"].([]any); done["resolved"] != 1.0 || done["open"] != 0.0 || len(left) != 1 {
		t.Errorf("resolved = %v", done)
	}
}

func TestHTTPOpensAGapAndASilentReadDoesNot(t *testing.T) {
	ts := newTestServerWith(t, func(c *memory.StoreConfig) { c.GapOnMiss = memory.GapMiss })
	open := func() float64 {
		t.Helper()
		n, _ := decode(t, doJSON(t, "GET", ts.URL, "/gaps", ""))["open"].(float64)
		return n
	}
	for path, payload := range map[string]string{
		"/recall":       `{"query":"` + gapQuestion + `","touch":false}`,
		"/recall#tag":   `{"query":"` + gapQuestion + `","tag":"infra"}`,
		"/recall_pack":  `{"query":"` + gapQuestion + `","source":"docs"}`,
		"/auto_context": `{"task":"` + gapQuestion + `"}`,
	} {
		resp := postJSON(t, ts.URL, path, payload)
		if resp.StatusCode != 200 {
			t.Fatalf("POST %s = %d", path, resp.StatusCode)
		}
		resp.Body.Close()
	}
	if n := open(); n != 0 {
		t.Fatalf("%v gap(s) opened by a silent, a narrowed read or a task", n)
	}
	postJSON(t, ts.URL, "/recall", `{"query":"`+gapQuestion+`"}`).Body.Close()
	if n := open(); n != 1 {
		t.Errorf("open = %v", n)
	}
}
