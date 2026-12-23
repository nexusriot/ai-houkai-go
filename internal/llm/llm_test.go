package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/configfile"
)

func TestWhichEndpointsAreLocal(t *testing.T) {
	for url, local := range map[string]bool{
		"http://localhost:11434/v1":         true,
		"http://127.0.0.1":                  true,
		"http://[::1]:1":                    true,
		"http://[::ffff:127.0.0.1]":         true,
		"http://[fd00::1]":                  true,
		"http://192.168.1.4:11434":          true,
		"http://10.0.0.2":                   true,
		"http://169.254.1.1":                true,
		"http://host.docker.internal:1":     true,
		"http://API.LocalHost":              true,
		"https://api.openai.com/v1":         false,
		"http://10.example.com":             false,
		"http://gpu-box:11434":              false,
		"http://evil.com\\@localhost":       false,
		"http://localhost@evil.com":         false,
		"http://localhost.evil.com":         false,
		"http://0.0.0.0":                    false,
		"http://[::]":                       false,
		"":                                  false,
		"nonsense":                          false,
		"http://8.8.8.8":                    false,
		"http://[::ffff:8.8.8.8]":           false,
		"http://localhost:bad-port@evil.io": false,
	} {
		if got := EndpointIsLocal(url); got != local {
			t.Errorf("EndpointIsLocal(%q) = %v", url, got)
		}
	}
}

func TestJSONIsFoundInAChattyReply(t *testing.T) {
	for _, text := range []string{
		`{"a": 1}`, "Here you go:\n```json\n{\"a\": 1}\n```\nbye", `x {"a": 1} y`,
		`set {b} then {"a": 1}`, `[1] then {"a": 1}`, `[{"a": 1}]`,
	} {
		m, err := ParseJSONReply[map[string]any](text)
		if err != nil || !reflect.DeepEqual(m, map[string]any{"a": 1.0}) {
			t.Errorf("map from %q: %v, %v", text, m, err)
		}
		s, err := ParseJSONReply[struct{ A int }](text)
		if err != nil || s.A != 1 {
			t.Errorf("struct from %q: %v, %v", text, s, err)
		}
	}
	list, err := ParseJSONReply[[]int]("numbers: [1, 2]")
	if err != nil || !reflect.DeepEqual(list, []int{1, 2}) {
		t.Errorf("list: %v, %v", list, err)
	}
}

func TestNoJSONIsAnError(t *testing.T) {
	for _, text := range []string{"", "none", "{broken", "[1]"} {
		_, err := ParseJSONReply[map[string]any](text)
		if err == nil || err.Error() != "the model's reply holds no JSON dict" {
			t.Errorf("%q: %v", text, err)
		}
	}
	if _, err := ParseJSONReply[[]int](`{"a": 1}`); err == nil ||
		err.Error() != "the model's reply holds no JSON list" {
		t.Errorf("list: %v", err)
	}
	if _, err := ParseJSONReply[struct{ A int }](`{"a": "x", "b": {"a": 1}}`); err == nil {
		t.Error("the inner object must not stand in for the outer one")
	}
}

func TestSpecs(t *testing.T) {
	for spec, want := range map[string]string{
		"gemini:x": "Unknown LLM provider 'gemini' in spec 'gemini:x' — expected one of ollama, openai, anthropic",
		"ollama":   "LLM spec 'ollama' is missing a model — expected e.g. 'ollama:MODEL'",
		"ollama: ": "LLM spec 'ollama: ' is missing a model — expected e.g. 'ollama:MODEL'",
	} {
		if m, err := Build(spec, 0); m != nil || err == nil || err.Error() != want {
			t.Errorf("Build(%q) = %v, %v", spec, m, err)
		}
	}
	if m, err := Build("", 0); m != nil || err != nil {
		t.Errorf("no spec: %v, %v", m, err)
	}
}

type seenRequest struct {
	path   string
	header http.Header
	body   map[string]any
}

// serve answers requests with replies in turn, the last one repeatedly.
func serve(t *testing.T, seen *[]seenRequest, replies ...func(http.ResponseWriter)) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, _ := io.ReadAll(r.Body)
		req := seenRequest{path: r.URL.Path, header: r.Header}
		_ = json.Unmarshal(data, &req.body)
		*seen = append(*seen, req)
		replies[min(len(*seen), len(replies))-1](w)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func text(body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { _, _ = io.WriteString(w, body) }
}

func status(code int) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { http.Error(w, "sorry", code) }
}

func mustBuild(t *testing.T, spec string, maxTokens int) LLM {
	t.Helper()
	m, err := Build(spec, maxTokens)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

const chatReply = `{"choices": [{"message": {"content": "hi"}}]}`

func TestOllamaRequest(t *testing.T) {
	var seen []seenRequest
	t.Setenv("OLLAMA_BASE_URL", serve(t, &seen, text(chatReply))+"/")
	m := mustBuild(t, "ollama:m:8b", 0)
	got, err := m.Complete(context.Background(), "sys", "user", true)
	if got != "hi" || err != nil {
		t.Fatalf("%q, %v", got, err)
	}
	if got, err := m.Complete(context.Background(), "", "user", false); got != "hi" || err != nil {
		t.Fatalf("%q, %v", got, err)
	}
	full := map[string]any{"model": "m:8b",
		"messages": []any{map[string]any{"role": "system", "content": "sys"},
			map[string]any{"role": "user", "content": "user"}},
		"response_format": map[string]any{"type": "json_object"}}
	plain := map[string]any{"model": "m:8b",
		"messages": []any{map[string]any{"role": "user", "content": "user"}}}
	if seen[0].path != "/v1/chat/completions" || !reflect.DeepEqual(seen[0].body, full) ||
		!reflect.DeepEqual(seen[1].body, plain) {
		t.Fatalf("requests: %+v", seen)
	}
}

func TestReplies(t *testing.T) {
	for _, c := range []struct{ body, want, err string }{
		{`{"choices": [{"message": {"content": null}}]}`, "", ""},
		{`{"choices": []}`, "", "no choices"},
		{`<html>`, "", "unreadable"},
	} {
		var seen []seenRequest
		t.Setenv("OLLAMA_BASE_URL", serve(t, &seen, text(c.body)))
		got, err := mustBuild(t, "ollama:m", 0).Complete(context.Background(), "", "u", false)
		if got != c.want || (err == nil) != (c.err == "") ||
			err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: %q, %v", c.body, got, err)
		}
	}
}

func TestOpenAIRequest(t *testing.T) {
	var seen []seenRequest
	t.Setenv("OPENAI_BASE_URL", serve(t, &seen, text(chatReply))+"/v1")
	t.Setenv("OPENAI_API_KEY", "")
	m := mustBuild(t, "openai:gpt", 0)
	if _, err := m.Complete(context.Background(), "", "u", false); err == nil ||
		!strings.Contains(err.Error(), "OPENAI_API_KEY") || len(seen) != 0 {
		t.Fatalf("missing key: %v, %d requests", err, len(seen))
	}
	t.Setenv("OPENAI_API_KEY", "test-key")
	if got, err := m.Complete(context.Background(), "s", "u", true); got != "hi" || err != nil {
		t.Fatalf("%q, %v", got, err)
	}
	if seen[0].path != "/v1/chat/completions" ||
		seen[0].header.Get("Authorization") != "Bearer test-key" ||
		seen[0].body["response_format"] == nil {
		t.Fatalf("request: %+v", seen[0])
	}
}

func TestAnthropicRequest(t *testing.T) {
	var seen []seenRequest
	t.Setenv("ANTHROPIC_BASE_URL", serve(t, &seen, text(
		`{"content": [{"type": "text", "text": "a"}, {"type": "tool_use"}, {"type": "text", "text": "b"}]}`)))
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ANTHROPIC_AUTH_TOKEN", "")
	m := mustBuild(t, "anthropic:claude", 400)
	if _, err := m.Complete(context.Background(), "", "u", false); err == nil || len(seen) != 0 {
		t.Fatalf("missing key: %v, %d requests", err, len(seen))
	}
	t.Setenv("ANTHROPIC_API_KEY", "test-key")
	if got, err := m.Complete(context.Background(), "sys", "u", true); got != "ab" || err != nil {
		t.Fatalf("%q, %v", got, err)
	}
	want := map[string]any{"model": "claude", "max_tokens": 400.0, "system": "sys",
		"messages": []any{map[string]any{"role": "user", "content": "u"}}}
	if seen[0].path != "/v1/messages" || seen[0].header.Get("x-api-key") != "test-key" ||
		seen[0].header.Get("anthropic-version") != "2023-06-01" || !reflect.DeepEqual(seen[0].body, want) {
		t.Fatalf("request: %+v", seen[0])
	}
}

func TestRetries(t *testing.T) {
	old := retryDelay
	retryDelay = time.Millisecond
	t.Cleanup(func() { retryDelay = old })
	t.Setenv("OPENAI_API_KEY", "test-key")
	for _, c := range []struct {
		name     string
		replies  []func(http.ResponseWriter)
		requests int
		err      string
	}{
		{"passing trouble", []func(http.ResponseWriter){status(503), status(429), text(chatReply)}, 3, ""},
		{"lasting trouble", []func(http.ResponseWriter){status(500)}, 3, "openai: HTTP 500: sorry"},
		{"refused", []func(http.ResponseWriter){status(400)}, 1, "openai: HTTP 400: sorry"},
	} {
		var seen []seenRequest
		t.Setenv("OPENAI_BASE_URL", serve(t, &seen, c.replies...))
		_, err := mustBuild(t, "openai:m", 0).Complete(context.Background(), "", "u", false)
		if len(seen) != c.requests || (err == nil) != (c.err == "") || err != nil && err.Error() != c.err {
			t.Errorf("%s: %d requests, %v", c.name, len(seen), err)
		}
	}
}

func TestARedirectIsNotFollowed(t *testing.T) {
	var elsewhere, seen []seenRequest
	target := serve(t, &elsewhere, text(chatReply))
	t.Setenv("OLLAMA_BASE_URL", serve(t, &seen, func(w http.ResponseWriter) {
		w.Header().Set("Location", target)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	_, err := mustBuild(t, "ollama:m", 0).Complete(context.Background(), "", "u", false)
	if err == nil || len(elsewhere) != 0 {
		t.Fatalf("text was sent on: %v, %d", err, len(elsewhere))
	}
}

func TestConsent(t *testing.T) {
	t.Setenv("OLLAMA_BASE_URL", "https://models.example.com")
	m := mustBuild(t, "ollama:m", 0)
	err := RequireConsent(m, false)
	var external *ExternalEndpointError
	if !errors.As(err, &external) || external.Host != "models.example.com" ||
		!strings.Contains(err.Error(), "--accept-external-llm") {
		t.Fatalf("got %v", err)
	}
	if err := RequireConsent(m, true); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OLLAMA_BASE_URL", "")
	if err := RequireConsent(m, false); err != nil {
		t.Fatal(err)
	}
}

func TestConsentInTheConfigFile(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("AI_HOUKAI_CONFIG", "")
	t.Setenv("AI_HOUKAI_LLM", "")
	old := configfile.SystemPath
	configfile.SystemPath = filepath.Join(home, "none.toml")
	t.Cleanup(func() { configfile.SystemPath = old })
	path := filepath.Join(home, ".config", "ai_houkai", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	for value, agreed := range map[string]bool{"true": true, "false": false, `"yes"`: false, "1": false} {
		body := "[llm]\nmodel = \"ollama:m\"\nallow_external = " + value + "\n"
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := LoadConfig()
		if err != nil || cfg != (Config{"ollama:m", agreed}) {
			t.Errorf("%s: %+v, %v", value, cfg, err)
		}
	}
	t.Setenv("AI_HOUKAI_LLM", "openai:x")
	if cfg, err := LoadConfig(); err != nil || cfg.Model != "openai:x" {
		t.Errorf("the environment comes first: %+v, %v", cfg, err)
	}
}
