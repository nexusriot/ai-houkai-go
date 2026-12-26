package httpserver_test

// Input nobody should send and everybody does: broken text, numbers that are
// none, unusable paths, services that are away. Port of the HTTP half of
// upstream's tests/test_rough_input.py.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/embed"
	"github.com/nexusriot/ai-houkai-go/internal/httpserver"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

const roughToken = "rough"

// roughCall sends one authorised request; the body goes out as it is.
func roughCall(t *testing.T, base, method, path string, body []byte) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequest(method, base+path, bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+roughToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("%s %s: the answer is not a JSON object: %v", method, path, err)
	}
	return resp.StatusCode, out
}

func TestABadRequestIsTheCallersFault(t *testing.T) {
	// Half of a surrogate pair, as a client that cut an emoji in two sends it,
	// and the same accident in a client that writes raw bytes.
	half := `"cut in two \ud83d"`
	for _, c := range []struct{ path, body string }{
		{"/memories", `{"text": "x", "source": 5}`},
		{"/memories", `{"text": "x", "importance": "nan"}`},
		{"/memories", `{"text": "x", "ttl_seconds": Infinity}`},
		{"/memories", `{"text": "x", "ttl_seconds": 1e999}`},
		{"/memories", `{"text": ` + half + `}`},
		{"/memories", `{"text": "low half \udc00 alone"}`},
		{"/memories", `{"text": "two high halves \ud83d\ud83d"}`},
		{"/memories", "{\"text\": \"cut in two \xf0\x9f\"}"},
		{"/memories", `{"text": "x", "tags": [` + half + `]}`},
		{"/memories", `{"text": "x", "importance": NaN}`},
		{"/memories", strings.Repeat("[", 100_000)},
		{"/memories", `{"text": ` + strings.Repeat("9", 5000) + `}`},
		{"/memories", `{"text": "x", "valid_from": 5, "valid_until": 3}`},
		{"/recall", `{"query": ` + half + `}`},
		{"/recall", `{"query": "x", "source": ["a"]}`},
		{"/recall", `{"query": "x", "tag": 7}`},
		{"/recall", `{"query": "x", "since": "nan"}`},
		{"/recall", `{"query": "x", "until": "1e999"}`},
		{"/recall", `{"query": "x", "as_of": "-inf"}`},
		{"/recall", `{"query": "x", "k": "many"}`},
		{"/recall", `{"query": "x", "expand": "links"}`},
		{"/recall", `{"query": "x", "expand": {"depth": "far"}}`},
		{"/recall", `{"query": "x", "graph": "nan"}`},
		{"/recall", `{"query": "x", "source": "cut in two \ud83d"}`},
		{"/memories/batch", `{"items": [{"text": "fine"}, {"text": ` + half + `}]}`},
		{"/export", `{"path": ""}`},
		{"/export", `{"path": 7}`},
		{"/recall", `{"query": "x", "min_cosine": "inf"}`},
		{"/recall_pack", `{"query": "x", "separator": 3, "min_importance": NaN}`},
		{"/recall_pack", `{"query": "x", "min_importance": "nan"}`},
		{"/auto_context", `{"task": ` + half + `}`},
		{"/export", `{"path": " "}`},
		{"/import", `{"path": "\t"}`},
		{"/import", `{"path": "/` + strings.Repeat("x", 5000) + `"}`},
		{"/export", `{"path": "/dev/null/below/a/file.ahkai"}`},
	} {
		name := c.path + " " + c.body
		if len(name) > 80 {
			name = name[:80]
		}
		t.Run(name, func(t *testing.T) {
			ts, store := newTestServer(t, roughToken)
			status, answer := roughCall(t, ts.URL, "POST", c.path, []byte(c.body))
			if _, ok := answer["error"]; status != 400 || !ok || len(answer) != 1 {
				t.Errorf("status %d, answer %v; want 400 and only an error", status, answer)
			}
			if n, err := store.Count(context.Background()); err != nil || n != 0 {
				t.Errorf("count = %d, %v; nothing may be written", n, err)
			}
		})
	}
}

// A paired escape, and U+FFFD typed on purpose, are text like any other.
func TestWholeCharactersAreNotMistakenForBrokenOnes(t *testing.T) {
	ts, store := newTestServer(t, roughToken)
	for _, body := range []string{
		`{"text": "a whole emoji \ud83d\ude00 here"}`,
		`{"text": "a replacement character \ufffd typed on purpose"}`,
		`{"text": "a backslash before a u: C:\\users\\ud83d"}`,
		"{\"text\": \"raw emoji \xf0\x9f\x98\x80\"}",
	} {
		if status, answer := roughCall(t, ts.URL, "POST", "/memories", []byte(body)); status != 201 {
			t.Errorf("%s: status %d, %v", body, status, answer)
		}
	}
	if n, _ := store.Count(context.Background()); n != 4 {
		t.Errorf("count = %d, want 4", n)
	}
}

func TestABlankPathLeavesNoFileBehind(t *testing.T) {
	ts, _ := newTestServer(t, roughToken)
	dir := t.TempDir()
	t.Chdir(dir)
	if status, _ := roughCall(t, ts.URL, "POST", "/export", []byte(`{"path": " "}`)); status != 400 {
		t.Errorf("status = %d, want 400", status)
	}
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("files left behind: %v", left)
	}
}

func TestMoreResultsThanCanBeCountedAreAllOfThem(t *testing.T) {
	ts, store := newTestServer(t, roughToken)
	for i := range 7 {
		if _, _, _, err := store.Remember(context.Background(), fmt.Sprintf("note %d", i), memory.RememberOpts{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []string{"1000000000000", "1e300", `"` + strings.Repeat("9", 40) + `"`} {
		status, answer := roughCall(t, ts.URL, "POST", "/recall", []byte(`{"query": "note", "k": `+k+`}`))
		if got, _ := answer["results"].([]any); status != 200 || len(got) != 7 {
			t.Errorf("k=%s: status %d, %d results; want 200 and 7: %v", k, status, len(got), answer["error"])
		}
	}
	status, answer := roughCall(t, ts.URL, "GET", "/recall?query=note&k="+strings.Repeat("9", 40), nil)
	if got, _ := answer["results"].([]any); status != 200 || len(got) != 7 {
		t.Errorf("GET: status %d, %d results; want 200 and 7: %v", status, len(got), answer["error"])
	}
}

func TestAnArchiveThatIsNotThereIsStillNotFound(t *testing.T) {
	ts, _ := newTestServer(t, roughToken)
	body := fmt.Sprintf(`{"path": %q}`, filepath.Join(t.TempDir(), "none.ahkai"))
	if status, answer := roughCall(t, ts.URL, "POST", "/import", []byte(body)); status != 404 {
		t.Errorf("status %d, answer %v; want 404", status, answer)
	}
}

// logTo collects the standard logger's lines for the length of a test.
func logTo(t *testing.T) *lockedBuffer {
	t.Helper()
	buf := &lockedBuffer{}
	old := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(old) })
	return buf
}

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// service is an embedding service: slow, away or fussy when told to be.
type service struct {
	stubEmbedder
	mu      sync.Mutex
	err     error
	asked   int
	short   bool          // answer with no vectors at all
	hold    chan struct{} // non-nil: wait for it to close before answering
	started chan struct{}
	once    sync.Once
}

func (e *service) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	e.mu.Lock()
	e.asked++
	err, hold, short := e.err, e.hold, e.short
	e.mu.Unlock()
	if e.started != nil {
		e.once.Do(func() { close(e.started) })
	}
	if hold != nil {
		<-hold
	}
	if err != nil {
		return nil, err
	}
	if short {
		return nil, nil
	}
	return e.stubEmbedder.Embed(ctx, texts)
}

func newServiceServer(t *testing.T, svc *service) (*httptest.Server, *memory.MemoryStore) {
	t.Helper()
	dir := t.TempDir()
	backend, err := vector.NewChromem(filepath.Join(dir, "s"), "rough", 16)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	svc.stubEmbedder = stubEmbedder{dim: 16}
	// The first row is written with the service answering.
	hold := svc.hold
	svc.hold = nil
	store := memory.NewMemoryStore(backend, svc, memory.DefaultStoreConfig(dir, "rough"))
	if _, _, _, err := store.Remember(context.Background(), "one row", memory.RememberOpts{}); err != nil {
		t.Fatal(err)
	}
	svc.mu.Lock()
	svc.hold = hold
	svc.mu.Unlock()
	ts := httptest.NewServer(httpserver.New(store, dir, "rough", roughToken).Handler())
	t.Cleanup(ts.Close)
	return ts, store
}

func TestAnEmbedderFailureIsNotAnInternalError(t *testing.T) {
	for _, c := range []struct {
		name   string
		err    error
		status int
	}{
		{"away", errors.New("Post http://secret.internal/v1/embeddings: connection refused"), 503},
		{"refused", fmt.Errorf("openai embed: HTTP 400: text is too long (%w)", embed.ErrRefused), 400},
	} {
		for _, req := range []struct{ path, body string }{
			{"/recall", `{"query": "never asked"}`},
			{"/memories", `{"text": "new"}`},
		} {
			t.Run(c.name+req.path, func(t *testing.T) {
				svc := &service{}
				ts, store := newServiceServer(t, svc)
				logTo(t)
				svc.mu.Lock()
				svc.err = c.err
				svc.mu.Unlock()
				status, answer := roughCall(t, ts.URL, "POST", req.path, []byte(req.body))
				text, _ := answer["error"].(string)
				if status != c.status || text == "" || strings.Contains(text, "secret") {
					t.Errorf("status %d, answer %v; want %d and no address", status, answer, c.status)
				}
				if n, _ := store.Count(context.Background()); n != 1 {
					t.Errorf("count = %d, want 1", n)
				}
			})
		}
	}
}

func TestAnInternalErrorCanBeFoundInTheLog(t *testing.T) {
	svc := &service{}
	ts, _ := newServiceServer(t, svc)
	logged := logTo(t)
	// An answer with fewer vectors than texts is a fault of the wiring: not
	// of the request, and not of a service that is merely away.
	svc.mu.Lock()
	svc.short = true
	svc.mu.Unlock()
	status, answer := roughCall(t, ts.URL, "POST", "/recall", []byte(`{"query": "x"}`))
	id, _ := answer["request_id"].(string)
	if status != 500 || len(answer) != 2 || answer["error"] != "internal server error" || len(id) != 12 {
		t.Fatalf("status %d, answer %v", status, answer)
	}
	if text := logged.String(); !strings.Contains(text, id) || !strings.Contains(text, "expected 1 vector") {
		t.Errorf("the log does not explain request %s:\n%s", id, text)
	}
}

func TestMetricsInThePrometheusFormat(t *testing.T) {
	ts, _ := newTestServer(t, "")
	roughGet := func(path string) (int, string, string) {
		resp, err := http.Get(ts.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, resp.Header.Get("Content-Type"), string(body)
	}
	if status, _, body := roughGet("/recall?query=anything&k=1"); status != 200 {
		t.Fatalf("recall: %d %s", status, body)
	}
	status, kind, page := roughGet("/metrics?format=prometheus")
	if status != 200 || kind != "text/plain; version=0.0.4; charset=utf-8" {
		t.Errorf("status %d, content type %q", status, kind)
	}
	for _, line := range []string{
		"# TYPE ai_houkai_calls_total counter\n",
		`ai_houkai_calls_total{op="recall"} 1` + "\n",
		"ai_houkai_recall_latency_seconds_count 1\n",
		"ai_houkai_memories 0\n",
	} {
		if !strings.Contains(page, line) {
			t.Errorf("the page lacks %q:\n%s", line, page)
		}
	}
	if strings.Contains(page, "ai_houkai_quota") {
		t.Error("quota families without a cap")
	}
	// The JSON form is what it was, asked for by name or not at all.
	for _, path := range []string{"/metrics", "/metrics?format=json"} {
		status, kind, body := roughGet(path)
		var m map[string]any
		if err := json.Unmarshal([]byte(body), &m); err != nil || status != 200 || kind != "application/json" {
			t.Fatalf("%s: %d %q %v", path, status, kind, err)
		}
		if m["calls"].(map[string]any)["recall"] != float64(1) || m["recall_stage_ms"] == nil {
			t.Errorf("%s: %v", path, m)
		}
		if _, ok := m["recall_latency_ms"].(map[string]any)["sum"]; !ok {
			t.Errorf("%s: recall_latency_ms has no sum: %v", path, m["recall_latency_ms"])
		}
	}
	if status, _, body := roughGet("/metrics?format=xml"); status != 400 ||
		!strings.Contains(body, "format: must be json or prometheus") {
		t.Errorf("format=xml: %d %s", status, body)
	}
}

func TestAHungEmbedderDoesNotHoldReady(t *testing.T) {
	t.Setenv("AI_HOUKAI_READY_TIMEOUT", "0.2")
	svc := &service{hold: make(chan struct{})}
	ts, _ := newServiceServer(t, svc)
	svc.mu.Lock()
	before := svc.asked
	svc.mu.Unlock()
	defer close(svc.hold)

	var slowest atomic.Int64
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			t0 := time.Now()
			resp, err := http.Get(ts.URL + "/ready")
			if err != nil {
				t.Error(err)
				return
			}
			defer resp.Body.Close()
			var body map[string]any
			_ = json.NewDecoder(resp.Body).Decode(&body)
			if d := int64(time.Since(t0)); d > slowest.Load() {
				slowest.Store(d)
			}
			emb, _ := body["checks"].(map[string]any)["embedder"].(map[string]any)
			if resp.StatusCode != 503 || len(emb) != 1 || emb["ok"] != false {
				t.Errorf("status %d, body %v", resp.StatusCode, body)
			}
		}()
	}
	wg.Wait()
	if d := time.Duration(slowest.Load()); d > 3*time.Second {
		t.Errorf("/ready took %v with a 0.2s deadline", d)
	}
	// A second round finds the failure cached, or the first probe still out.
	if resp, err := http.Get(ts.URL + "/ready"); err == nil {
		resp.Body.Close()
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.asked-before != 1 {
		t.Errorf("the embedder was asked %d times; only one probe may be in flight", svc.asked-before)
	}
}

// Port of upstream test_any_other_method_is_refused_in_json: a method no
// route takes is answered in JSON, and for one the protocol knows, with the
// methods the path does take.
func TestAnyOtherMethodIsRefusedInJSON(t *testing.T) {
	ts, _ := newTestServer(t, "")
	for _, method := range []string{"PUT", "OPTIONS", "BREW"} {
		req, err := http.NewRequest(method, ts.URL+"/memories", strings.NewReader("{}"))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("%s: Content-Type = %q", method, ct)
		}
		allow := resp.Header.Get("Allow")
		if body := decode(t, resp); body["error"] == nil {
			t.Errorf("%s: no error in %v", method, body)
		}
		// Upstream lists "GET, POST"; this router also answers HEAD where it
		// answers GET, and says so.
		if method != "BREW" && (resp.StatusCode != 405 || allow != "GET, HEAD, POST") {
			t.Errorf("%s: status %d, Allow %q; want 405 and \"GET, HEAD, POST\"", method, resp.StatusCode, allow)
		}
	}
}
