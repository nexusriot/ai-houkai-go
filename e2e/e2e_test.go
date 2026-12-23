//go:build e2e

// Package e2e drives the shipped binaries — houkai, ai-houkai-serve,
// ai-houkai-mcp and ai-houkai-hook — as real processes, the way a user or an agent host does.
//
// It is meant to run inside the containers built from e2e/Dockerfile
// (`make e2e`): no network, read-only root filesystem, unprivileged user. The
// only thing the binaries need from outside is an embedding backend. In one
// image that is a deterministic stand-in for Ollama's /api/embed, in the other
// Ollama itself with a real model (HOUKAI_E2E_OLLAMA names its binary).
//
// The `e2e` build tag keeps this out of `go test ./...`. Outside the container
// (`go test -tags e2e ./e2e`) the binaries are built on the fly.
package e2e

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

const embedDim = 384 // the store's default embed_dim

var (
	binDir      string
	embedURL    string
	embedCalls  atomic.Int64
	realModel   bool
	wordPattern = regexp.MustCompile(`[a-z0-9]+`)
)

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	binDir = os.Getenv("HOUKAI_E2E_BIN_DIR")
	if binDir == "" {
		dir, err := os.MkdirTemp("", "houkai-e2e-bin-")
		if err != nil {
			fmt.Fprintln(os.Stderr, "e2e:", err)
			return 1
		}
		defer os.RemoveAll(dir)
		build := exec.Command("go", "build", "-o", dir+string(os.PathSeparator), "../cmd/...")
		build.Stdout, build.Stderr = os.Stderr, os.Stderr
		if err := build.Run(); err != nil {
			fmt.Fprintln(os.Stderr, "e2e: building binaries:", err)
			return 1
		}
		binDir = dir
	}

	backend := http.HandlerFunc(fakeOllama)
	if ollama := os.Getenv("HOUKAI_E2E_OLLAMA"); ollama != "" {
		target, stop, err := startOllama(ollama)
		if err != nil {
			fmt.Fprintln(os.Stderr, "e2e:", err)
			return 1
		}
		defer stop()
		realModel = true
		proxy := httputil.NewSingleHostReverseProxy(target)
		backend = func(w http.ResponseWriter, r *http.Request) {
			embedCalls.Add(1)
			proxy.ServeHTTP(w, r)
		}
	}
	srv := httptest.NewServer(backend)
	defer srv.Close()
	embedURL = srv.URL

	return m.Run()
}

// startOllama runs a real Ollama on loopback and loads the model.
func startOllama(bin string) (*url.URL, func(), error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, nil, err
	}
	addr := l.Addr().String()
	l.Close()
	home, err := os.MkdirTemp("", "houkai-e2e-ollama-")
	if err != nil {
		return nil, nil, err
	}
	var logs bytes.Buffer
	cmd := exec.Command(bin, "serve")
	cmd.Env = append(os.Environ(), "HOME="+home, "OLLAMA_HOST="+addr,
		"OLLAMA_NOPRUNE=1", "OLLAMA_NO_CLOUD=1", "OLLAMA_KEEP_ALIVE=-1") // the model directory is read-only
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		return nil, nil, err
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	stop := func() {
		_ = cmd.Process.Signal(syscall.SIGTERM) // it ends its model runner too
		<-exited
		os.RemoveAll(home)
	}
	target := &url.URL{Scheme: "http", Host: addr}
	client := http.Client{Timeout: 60 * time.Second}
	deadline := time.Now().Add(60 * time.Second)
	for {
		resp, err := client.Post(target.String()+"/api/embed", "application/json",
			strings.NewReader(`{"model":"all-minilm","input":["warm up"]}`))
		if err == nil {
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return target, stop, nil
			}
			err = fmt.Errorf("HTTP %d: %s", resp.StatusCode, body)
			deadline = time.Time{} // it answered, so waiting will not help
		}
		select {
		case <-exited:
			deadline = time.Time{}
		default:
		}
		if time.Now().After(deadline) {
			stop()
			return nil, nil, fmt.Errorf("ollama did not embed: %w\n%s", err, logs.String())
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// fakeOllama implements POST /api/embed with a hashed bag-of-words vector:
// texts sharing words get a high cosine similarity, so ranking assertions are
// meaningful and fully deterministic.
func fakeOllama(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost || r.URL.Path != "/api/embed" {
		http.NotFound(w, r)
		return
	}
	var req struct {
		Input []string `json:"input"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	embedCalls.Add(1)
	out := make([][]float32, len(req.Input))
	for i, text := range req.Input {
		out[i] = embedText(text)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"embeddings": out})
}

func embedText(text string) []float32 {
	vec := make([]float32, embedDim)
	for _, word := range wordPattern.FindAllString(strings.ToLower(text), -1) {
		h := fnv.New32a()
		h.Write([]byte(word))
		vec[h.Sum32()%embedDim]++
	}
	var norm float64
	for _, v := range vec {
		norm += float64(v) * float64(v)
	}
	if norm == 0 {
		vec[0] = 1
		return vec
	}
	scale := float32(1 / math.Sqrt(norm))
	for i := range vec {
		vec[i] *= scale
	}
	return vec
}

// sandbox is one isolated installation: its own HOME and store. Every process
// gets an environment built from scratch, so nothing from the host (API keys,
// user config, a real store) can leak in.
type sandbox struct {
	t    *testing.T
	home string
}

func newSandbox(t *testing.T) *sandbox {
	t.Helper()
	return &sandbox{t: t, home: t.TempDir()}
}

func (s *sandbox) env(extra ...string) []string {
	return append([]string{
		"HOME=" + s.home,
		"PATH=" + binDir,
		"AI_HOUKAI_PATH=" + filepath.Join(s.home, "store"),
		"AI_HOUKAI_COLLECTION=e2e",
		"AI_HOUKAI_EMBED_PROVIDER=ollama",
		"AI_HOUKAI_OLLAMA_URL=" + embedURL,
	}, extra...)
}

func (s *sandbox) command(ctx context.Context, bin string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, filepath.Join(binDir, bin), args...)
	cmd.Env = s.env()
	cmd.Dir = s.home
	return cmd
}

// houkai runs the CLI to completion and returns its stdout, failing the test
// on a non-zero exit.
func (s *sandbox) houkai(args ...string) string {
	s.t.Helper()
	out, err := s.tryHoukai(args...)
	if err != nil {
		s.t.Fatalf("houkai %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	return out
}

func (s *sandbox) tryHoukai(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := s.command(ctx, "houkai", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		return stdout.String() + stderr.String(), err
	}
	return stdout.String(), nil
}

var storedPattern = regexp.MustCompile(`stored ([0-9a-f-]{36})`)

func (s *sandbox) remember(text string, flags ...string) string {
	s.t.Helper()
	out := s.houkai(append([]string{"remember", text}, flags...)...)
	m := storedPattern.FindStringSubmatch(out)
	if m == nil {
		s.t.Fatalf("remember %q: no id in output: %q", text, out)
	}
	return m[1]
}

type cliRow struct {
	ID   string
	Text string
	Type string
}

func (s *sandbox) rows(args ...string) []cliRow {
	s.t.Helper()
	out := s.houkai(append(args, "--format", "json")...)
	var rows []cliRow
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		s.t.Fatalf("houkai %s: not JSON: %v\n%s", strings.Join(args, " "), err, out)
	}
	return rows
}

func texts(rows []cliRow) []string {
	out := make([]string, len(rows))
	for i, r := range rows {
		out[i] = r.Text
	}
	return out
}

func contains(haystack []string, needle string) bool {
	for _, h := range haystack {
		if h == needle {
			return true
		}
	}
	return false
}

// TestHermetic proves the container really is cut off: with `--network none`
// the only interface is loopback. It guards against the suite being run in a
// way that quietly lets a binary reach a real embedding service.
func TestHermetic(t *testing.T) {
	if os.Getenv("HOUKAI_E2E_HERMETIC") == "" {
		t.Skip("not in the e2e container (HOUKAI_E2E_HERMETIC unset)")
	}
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatal(err)
	}
	for _, ifc := range ifaces {
		if ifc.Flags&net.FlagLoopback == 0 {
			t.Errorf("non-loopback interface %q present: run the container with --network none", ifc.Name)
		}
	}
	if err := os.WriteFile("/e2e/probe", nil, 0o600); err == nil {
		os.Remove("/e2e/probe")
		t.Error("root filesystem is writable: run the container with --read-only")
	}
	if os.Geteuid() == 0 {
		t.Error("running as root: run the container with --user 65534:65534")
	}
}

func TestCLIVersion(t *testing.T) {
	s := newSandbox(t)
	out := s.houkai("--version")
	want := os.Getenv("HOUKAI_E2E_VERSION")
	if want == "" {
		want = "houkai version"
	}
	if !strings.Contains(out, want) {
		t.Errorf("--version = %q, want it to contain %q", out, want)
	}
}

func TestCLILifecycle(t *testing.T) {
	s := newSandbox(t)
	before := embedCalls.Load()

	const (
		dbFact   = "the billing service stores invoices in postgres"
		deployFn = "deploys go out through the blue green pipeline"
	)
	dbID := s.remember(dbFact, "--tag", "infra", "--type", "semantic")
	s.remember(deployFn, "--type", "procedural")
	s.remember("lunch on friday was ramen", "--type", "episodic")

	if embedCalls.Load() == before {
		t.Fatal("the fake embedding server was never called")
	}

	// Each command is a fresh process: the store has to persist on disk.
	if got := s.rows("list"); len(got) != 3 {
		t.Fatalf("list returned %d memories, want 3: %v", len(got), texts(got))
	}

	got := s.rows("recall", "where are invoices stored in postgres", "-k", "1")
	if len(got) != 1 || got[0].ID != dbID {
		t.Fatalf("recall top hit = %+v, want %s (%q)", got, dbID, dbFact)
	}
	if got := s.rows("recall", "postgres invoices", "--type", "procedural"); contains(texts(got), dbFact) {
		t.Errorf("--type procedural returned a semantic memory: %v", texts(got))
	}

	if out := s.houkai("show", dbID); !strings.Contains(out, dbFact) {
		t.Errorf("show %s does not contain the text:\n%s", dbID, out)
	}

	// Export, wipe by forgetting, import into a second installation.
	archive := filepath.Join(s.home, "export.ahkai")
	s.houkai("export", archive)

	// Without --yes and with no terminal to confirm on, forget must not delete.
	s.houkai("forget", dbID)
	if got := s.rows("list"); len(got) != 3 {
		t.Fatalf("unconfirmed forget deleted something: list = %v", texts(got))
	}
	s.houkai("forget", "--yes", dbID)
	if got := s.rows("list"); len(got) != 2 || contains(texts(got), dbFact) {
		t.Fatalf("after forget, list = %v", texts(got))
	}

	other := newSandbox(t)
	other.houkai("import", "--yes", archive)
	if got := other.rows("list"); len(got) != 3 || !contains(texts(got), dbFact) {
		t.Fatalf("after import, list = %v, want all 3 originals", texts(got))
	}
}

func TestCLIFailsCleanlyWithoutEmbedder(t *testing.T) {
	s := newSandbox(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := s.command(ctx, "houkai", "remember", "this cannot be embedded")
	// Loopback port 1 has no listener; the refusal is immediate.
	cmd.Env = s.env("AI_HOUKAI_OLLAMA_URL=http://127.0.0.1:1")
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("remember succeeded with no embedding backend:\n%s", out)
	}
	if strings.Contains(string(out), "panic") || strings.Contains(string(out), "goroutine ") {
		t.Errorf("remember crashed instead of reporting an error:\n%s", out)
	}
	if got := s.rows("list"); len(got) != 0 {
		t.Errorf("a failed remember left %d memories behind", len(got))
	}
}

// --- HTTP server -----------------------------------------------------------

type httpAPI struct {
	t     *testing.T
	base  string
	token string
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// startServe launches ai-houkai-serve and waits for /health. The returned stop
// func sends SIGTERM and reports how the process exited.
func (s *sandbox) startServe(token string, env ...string) (*httpAPI, func() error) {
	s.t.Helper()
	port := freePort(s.t)
	cmd := s.command(context.Background(), "ai-houkai-serve")
	cmd.Env = append(s.env(
		"AI_HOUKAI_HTTP_HOST=127.0.0.1",
		fmt.Sprintf("AI_HOUKAI_HTTP_PORT=%d", port),
		"AI_HOUKAI_HTTP_TOKEN="+token,
	), env...)
	var logs bytes.Buffer
	cmd.Stdout, cmd.Stderr = &logs, &logs
	if err := cmd.Start(); err != nil {
		s.t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()

	stopped := false
	stop := func() error {
		if stopped {
			return nil
		}
		stopped = true
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-exited:
			return err
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
			return fmt.Errorf("server did not exit within 15s of SIGTERM\n%s", logs.String())
		}
	}
	s.t.Cleanup(func() { _ = stop() })

	api := &httpAPI{t: s.t, base: fmt.Sprintf("http://127.0.0.1:%d", port), token: token}
	deadline := time.Now().Add(15 * time.Second)
	for {
		resp, err := http.Get(api.base + "/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return api, stop
			}
		}
		select {
		case err := <-exited:
			s.t.Fatalf("ai-houkai-serve exited during startup: %v\n%s", err, logs.String())
		default:
		}
		if time.Now().After(deadline) {
			s.t.Fatalf("ai-houkai-serve never became healthy\n%s", logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// do sends a request (with the bearer token unless auth is false) and returns
// the status and decoded JSON object.
func (a *httpAPI) do(method, path string, body any, auth bool) (int, map[string]any) {
	a.t.Helper()
	var reader io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			a.t.Fatal(err)
		}
		reader = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, a.base+path, reader)
	if err != nil {
		a.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth && a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		a.t.Fatalf("%s %s: %v", method, path, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		a.t.Fatalf("%s %s: HTTP %d, body is not a JSON object: %s", method, path, resp.StatusCode, raw)
	}
	return resp.StatusCode, out
}

func (a *httpAPI) expect(want int, method, path string, body any) map[string]any {
	a.t.Helper()
	status, out := a.do(method, path, body, true)
	if status != want {
		a.t.Fatalf("%s %s: HTTP %d, want %d: %v", method, path, status, want, out)
	}
	return out
}

func resultTexts(t *testing.T, payload map[string]any, key string) []string {
	t.Helper()
	list, ok := payload[key].([]any)
	if !ok {
		t.Fatalf("payload has no %q array: %v", key, payload)
	}
	out := make([]string, len(list))
	for i, item := range list {
		m, _ := item.(map[string]any)
		out[i], _ = m["text"].(string)
	}
	return out
}

func TestHTTPServer(t *testing.T) {
	s := newSandbox(t)
	const cliFact = "the cache layer is redis with a ten minute ttl"
	s.remember(cliFact)

	api, stop := s.startServe("s3cret-e2e-token")

	// Liveness and readiness are open; everything else needs the token.
	if status, out := api.do("GET", "/health", nil, false); status != 200 || out["status"] != "ok" {
		t.Errorf("GET /health = %d %v", status, out)
	}
	if status, out := api.do("GET", "/ready", nil, false); status != 200 || out["ready"] != true {
		t.Errorf("GET /ready = %d %v", status, out)
	}
	if status, _ := api.do("GET", "/memories", nil, false); status != 401 {
		t.Errorf("GET /memories without a token = %d, want 401", status)
	}

	// The server sees what the CLI wrote before it started.
	listed := api.expect(200, "GET", "/memories", nil)
	if got := resultTexts(t, listed, "memories"); !contains(got, cliFact) {
		t.Fatalf("GET /memories = %v, want the CLI-written memory", got)
	}

	const httpFact = "search is backed by an opensearch cluster"
	created := api.expect(201, "POST", "/memories", map[string]any{
		"text": httpFact, "type": "semantic", "tags": []string{"infra"},
	})
	id, _ := created["id"].(string)
	if id == "" || created["stored"] != true {
		t.Fatalf("POST /memories = %v", created)
	}

	fetched := api.expect(200, "GET", "/memories/"+id, nil)
	if fetched["text"] != httpFact {
		t.Errorf("GET /memories/%s text = %v", id, fetched["text"])
	}

	recalled := api.expect(200, "POST", "/recall", map[string]any{"query": "opensearch search cluster", "k": 1})
	if got := resultTexts(t, recalled, "results"); len(got) != 1 || got[0] != httpFact {
		t.Errorf("POST /recall = %v, want [%q]", got, httpFact)
	}

	if status, out := api.do("POST", "/memories", map[string]any{"type": "semantic"}, true); status != 400 {
		t.Errorf("POST /memories without text = %d %v, want 400", status, out)
	}
	api.expect(404, "GET", "/memories/00000000-0000-0000-0000-000000000000", nil)

	api.expect(200, "DELETE", "/memories/"+id, nil)
	api.expect(404, "GET", "/memories/"+id, nil)

	// SIGTERM is a graceful shutdown: exit status 0.
	if err := stop(); err != nil {
		t.Errorf("ai-houkai-serve after SIGTERM: %v", err)
	}

	// And the CLI, afterwards, sees the server's net effect.
	if got := texts(s.rows("list")); len(got) != 1 || got[0] != cliFact {
		t.Errorf("houkai list after the server ran = %v, want [%q]", got, cliFact)
	}
}

// --- MCP server ------------------------------------------------------------

// mcpClient speaks newline-delimited JSON-RPC to ai-houkai-mcp over stdio —
// hand-rolled on purpose, so the wire format is checked by something other
// than the library the server itself is built on.
type mcpClient struct {
	t      *testing.T
	stdin  io.WriteCloser
	lines  chan string
	nextID int
}

func (s *sandbox) startMCP(args ...string) (*mcpClient, func() error) {
	s.t.Helper()
	cmd := s.command(context.Background(), "ai-houkai-mcp", args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		s.t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		s.t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		s.t.Fatal(err)
	}

	lines := make(chan string, 16)
	done := make(chan error, 1)
	go func() {
		sc := bufio.NewScanner(stdout)
		sc.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
		done <- cmd.Wait()
	}()

	closed := false
	stop := func() error {
		if closed {
			return nil
		}
		closed = true
		// A host ends an MCP session by closing stdin.
		_ = stdin.Close()
		select {
		case err := <-done:
			return err
		case <-time.After(15 * time.Second):
			_ = cmd.Process.Kill()
			return fmt.Errorf("server did not exit within 15s of stdin closing\n%s", stderr.String())
		}
	}
	s.t.Cleanup(func() {
		_ = stop()
		if s.t.Failed() && stderr.Len() > 0 {
			s.t.Logf("ai-houkai-mcp stderr:\n%s", stderr.String())
		}
	})
	return &mcpClient{t: s.t, stdin: stdin, lines: lines}, stop
}

func (c *mcpClient) send(msg map[string]any) {
	c.t.Helper()
	msg["jsonrpc"] = "2.0"
	b, err := json.Marshal(msg)
	if err != nil {
		c.t.Fatal(err)
	}
	if _, err := c.stdin.Write(append(b, '\n')); err != nil {
		c.t.Fatalf("writing to ai-houkai-mcp: %v", err)
	}
}

// call sends a request and returns the matching response's result.
func (c *mcpClient) call(method string, params any) map[string]any {
	c.t.Helper()
	c.nextID++
	id := c.nextID
	c.send(map[string]any{"id": id, "method": method, "params": params})
	timeout := time.After(30 * time.Second)
	for {
		select {
		case line, ok := <-c.lines:
			if !ok {
				c.t.Fatalf("%s: ai-houkai-mcp closed stdout before answering", method)
			}
			var resp struct {
				ID     *int            `json:"id"`
				Result map[string]any  `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if err := json.Unmarshal([]byte(line), &resp); err != nil {
				c.t.Fatalf("%s: stdout line is not JSON-RPC: %q", method, line)
			}
			if resp.ID == nil || *resp.ID != id {
				continue // a notification or log message
			}
			if resp.Error != nil {
				c.t.Fatalf("%s: JSON-RPC error: %s", method, resp.Error)
			}
			return resp.Result
		case <-timeout:
			c.t.Fatalf("%s: no response within 30s", method)
		}
	}
}

// tool calls an MCP tool and decodes the JSON it returns as text content.
func (c *mcpClient) tool(name string, args map[string]any, into any) {
	c.t.Helper()
	res := c.call("tools/call", map[string]any{"name": name, "arguments": args})
	if res["isError"] == true {
		c.t.Fatalf("tool %s reported an error: %v", name, res)
	}
	content, _ := res["content"].([]any)
	if len(content) == 0 {
		c.t.Fatalf("tool %s returned no content: %v", name, res)
	}
	first, _ := content[0].(map[string]any)
	text, _ := first["text"].(string)
	if err := json.Unmarshal([]byte(text), into); err != nil {
		c.t.Fatalf("tool %s: result is not the expected JSON: %v\n%s", name, err, text)
	}
}

func TestMCPServer(t *testing.T) {
	s := newSandbox(t)
	const cliFact = "release branches are cut every second tuesday"
	s.remember(cliFact)

	c, stop := s.startMCP()

	init := c.call("initialize", map[string]any{
		"protocolVersion": "2024-11-05",
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]any{"name": "houkai-e2e", "version": "0"},
	})
	if init["serverInfo"] == nil || init["protocolVersion"] == nil {
		t.Fatalf("initialize result = %v", init)
	}
	c.send(map[string]any{"method": "notifications/initialized"})

	listed := c.call("tools/list", map[string]any{})
	tools, _ := listed["tools"].([]any)
	names := map[string]bool{}
	for _, tool := range tools {
		m, _ := tool.(map[string]any)
		name, _ := m["name"].(string)
		names[name] = true
	}
	for _, want := range []string{"remember", "recall", "get", "forget", "ready"} {
		if !names[want] {
			t.Errorf("tools/list is missing %q (got %d tools)", want, len(tools))
		}
	}

	const mcpFact = "the on call rotation hands over at nine on mondays"
	var stored struct {
		ID     string `json:"id"`
		Stored bool   `json:"stored"`
	}
	c.tool("remember", map[string]any{"text": mcpFact, "tags": []string{"ops"}}, &stored)
	if !stored.Stored || stored.ID == "" {
		t.Fatalf("remember = %+v", stored)
	}

	type hit struct {
		ID   string `json:"id"`
		Text string `json:"text"`
	}
	recall := func(query string) hit {
		t.Helper()
		var hits []hit
		c.tool("recall", map[string]any{"query": query, "k": 1}, &hits)
		if len(hits) != 1 {
			t.Fatalf("recall %q returned %d hits, want 1", query, len(hits))
		}
		return hits[0]
	}
	if got := recall("when does the on call rotation hand over"); got.ID != stored.ID {
		t.Errorf("recall top hit = %+v, want the memory just stored (%s)", got, stored.ID)
	}
	// Written by the CLI before this server started.
	if got := recall("release branches tuesday"); got.Text != cliFact {
		t.Errorf("recall top hit = %+v, want the CLI-written memory", got)
	}

	if err := stop(); err != nil {
		t.Errorf("ai-houkai-mcp after stdin closed: %v", err)
	}

	// The MCP write is on disk for the next process.
	if got := texts(s.rows("list")); len(got) != 2 || !contains(got, mcpFact) {
		t.Errorf("houkai list after the MCP session = %v, want both memories", got)
	}
}
