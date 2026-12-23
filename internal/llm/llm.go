// Package llm is one small interface to the language models the module can use.
//
// Build("provider:model", 0) understands ollama:, openai: and anthropic:.
// Endpoints and keys are read from the environment when a call is made, so a
// missing key surfaces where the caller can handle it.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/configfile"
)

// Providers are the accepted prefixes of a model spec.
var Providers = []string{"ollama", "openai", "anthropic"}

// MaxTokens is the reply limit used when Build is given none. Only Anthropic
// requires one.
const MaxTokens = 1024

const (
	defaultOllamaURL    = "http://localhost:11434"
	defaultOpenAIURL    = "https://api.openai.com/v1"
	defaultAnthropicURL = "https://api.anthropic.com"
	anthropicVersion    = "2023-06-01"

	ollamaTimeout = 120 * time.Second
	cloudTimeout  = 600 * time.Second
	cloudRetries  = 2
)

// retryDelay is the first pause before repeating a cloud request; it doubles
// up to maxRetryDelay. Tests shorten it.
var retryDelay = 500 * time.Millisecond

const maxRetryDelay = 8 * time.Second

// LLM is a language model that answers one prompt at a time.
type LLM interface {
	// Endpoint is where the text goes.
	Endpoint() string
	// Complete returns the reply. An empty system is left out; jsonMode asks
	// the provider for a JSON object where it has a switch for that.
	Complete(ctx context.Context, system, prompt string, jsonMode bool) (string, error)
}

// Config is the [llm] table with the environment applied.
type Config struct {
	Model         string // "provider:model"; "" when none is configured
	AllowExternal bool   // may memory text leave this machine
}

// LoadConfig reads the config files. AI_HOUKAI_LLM overrides the model.
func LoadConfig() (Config, error) {
	files, err := configfile.Load()
	if err != nil {
		return Config{}, err
	}
	return ConfigFrom(files)
}

// ConfigFrom is LoadConfig for config files already read.
func ConfigFrom(files map[string]any) (Config, error) {
	table, err := configfile.Table(files, "llm")
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	// Only a real true counts: agreeing by typo is not agreeing.
	cfg.AllowExternal, _ = table["allow_external"].(bool)
	if cfg.Model = os.Getenv("AI_HOUKAI_LLM"); cfg.Model != "" {
		return cfg, nil
	}
	model, set := table["model"]
	if s, ok := model.(string); ok {
		cfg.Model = s
	} else if set {
		return Config{}, fmt.Errorf("[llm] model must be a string — got %v", model)
	}
	return cfg, nil
}

// Build returns the model named by a "provider:model" spec, or nil for an
// empty spec. maxTokens limits a reply; 0 means MaxTokens.
func Build(spec string, maxTokens int) (LLM, error) {
	if spec == "" {
		return nil, nil
	}
	if maxTokens <= 0 {
		maxTokens = MaxTokens
	}
	provider, model, _ := strings.Cut(spec, ":")
	provider, model = strings.ToLower(strings.TrimSpace(provider)), strings.TrimSpace(model)
	if !slices.Contains(Providers, provider) {
		return nil, fmt.Errorf("Unknown LLM provider '%s' in spec '%s' — expected one of %s",
			provider, spec, strings.Join(Providers, ", "))
	}
	if model == "" {
		return nil, fmt.Errorf("LLM spec '%s' is missing a model — expected e.g. '%s:MODEL'",
			spec, provider)
	}
	switch provider {
	case "ollama":
		return ollama{model}, nil
	case "openai":
		return openAI{model}, nil
	}
	return anthropic{model, maxTokens}, nil
}

type message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type responseFormat struct {
	Type string `json:"type"`
}

type chatRequest struct {
	Model          string          `json:"model"`
	Messages       []message       `json:"messages"`
	ResponseFormat *responseFormat `json:"response_format,omitempty"`
}

func newChatRequest(model, system, prompt string, jsonMode bool) chatRequest {
	req := chatRequest{Model: model}
	if system != "" {
		req.Messages = append(req.Messages, message{"system", system})
	}
	req.Messages = append(req.Messages, message{"user", prompt})
	if jsonMode {
		req.ResponseFormat = &responseFormat{"json_object"}
	}
	return req
}

// chatContent takes the text out of a chat completion. A null content is an
// empty reply, a missing choice is an error.
func chatContent(provider string, data []byte) (string, error) {
	var resp struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", fmt.Errorf("%s: unreadable reply: %w", provider, err)
	}
	if len(resp.Choices) == 0 {
		return "", fmt.Errorf("%s: the reply holds no choices", provider)
	}
	return resp.Choices[0].Message.Content, nil
}

func envOr(name, fallback string) string {
	if v := os.Getenv(name); v != "" {
		return v
	}
	return fallback
}

// ollama speaks to Ollama's OpenAI-compatible endpoint.
type ollama struct{ model string }

func (o ollama) Endpoint() string {
	base := strings.TrimRight(envOr("OLLAMA_BASE_URL", defaultOllamaURL), "/")
	if strings.HasSuffix(base, "/v1") {
		return base
	}
	return base + "/v1"
}

func (o ollama) Complete(ctx context.Context, system, prompt string, jsonMode bool) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, ollamaTimeout)
	defer cancel()
	data, err := post(ctx, "ollama", o.Endpoint()+"/chat/completions", nil,
		newChatRequest(o.model, system, prompt, jsonMode), 0)
	if err != nil {
		return "", err
	}
	return chatContent("ollama", data)
}

type openAI struct{ model string }

func (o openAI) Endpoint() string { return envOr("OPENAI_BASE_URL", defaultOpenAIURL) }

func (o openAI) Complete(ctx context.Context, system, prompt string, jsonMode bool) (string, error) {
	key := os.Getenv("OPENAI_API_KEY")
	if key == "" {
		return "", errors.New("OPENAI_API_KEY is required for an 'openai:' model")
	}
	headers := map[string]string{"Authorization": "Bearer " + key}
	if org := os.Getenv("OPENAI_ORG_ID"); org != "" {
		headers["OpenAI-Organization"] = org
	}
	if project := os.Getenv("OPENAI_PROJECT_ID"); project != "" {
		headers["OpenAI-Project"] = project
	}
	data, err := post(ctx, "openai", strings.TrimRight(o.Endpoint(), "/")+"/chat/completions",
		headers, newChatRequest(o.model, system, prompt, jsonMode), cloudRetries)
	if err != nil {
		return "", err
	}
	return chatContent("openai", data)
}

type anthropic struct {
	model     string
	maxTokens int
}

func (a anthropic) Endpoint() string { return envOr("ANTHROPIC_BASE_URL", defaultAnthropicURL) }

// Complete ignores jsonMode: the API has no such switch, so the prompt asks
// for JSON and ParseJSONReply copes with what comes back.
func (a anthropic) Complete(ctx context.Context, system, prompt string, _ bool) (string, error) {
	headers := map[string]string{"anthropic-version": anthropicVersion}
	if key := os.Getenv("ANTHROPIC_API_KEY"); key != "" {
		headers["x-api-key"] = key
	}
	if token := os.Getenv("ANTHROPIC_AUTH_TOKEN"); token != "" {
		headers["Authorization"] = "Bearer " + token
	}
	if len(headers) == 1 {
		return "", errors.New("ANTHROPIC_API_KEY is required for an 'anthropic:' model")
	}
	data, err := post(ctx, "anthropic", strings.TrimRight(a.Endpoint(), "/")+"/v1/messages",
		headers, struct {
			Model     string    `json:"model"`
			MaxTokens int       `json:"max_tokens"`
			System    string    `json:"system,omitempty"`
			Messages  []message `json:"messages"`
		}{a.model, a.maxTokens, system, []message{{"user", prompt}}}, cloudRetries)
	if err != nil {
		return "", err
	}
	var resp struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
	}
	if err := json.Unmarshal(data, &resp); err != nil {
		return "", fmt.Errorf("anthropic: unreadable reply: %w", err)
	}
	var b strings.Builder
	for _, block := range resp.Content {
		if block.Type == "text" {
			b.WriteString(block.Text)
		}
	}
	return b.String(), nil
}

// httpClient follows no redirect: consent was given for one host, and a 307
// would send the memory text on to another.
var httpClient = &http.Client{
	Timeout:       cloudTimeout,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// post sends body as JSON and returns the reply. A failure that may pass
// (connection, timeout, rate limit, server error) is retried.
func post(ctx context.Context, provider, url string, headers map[string]string, body any,
	retries int) ([]byte, error) {
	payload, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	delay := retryDelay
	for ; ; retries-- {
		data, wait, again, err := postOnce(ctx, provider, url, headers, payload)
		if err == nil || !again || retries <= 0 || ctx.Err() != nil {
			return data, err
		}
		if wait <= 0 || wait > time.Minute {
			wait = delay - time.Duration(rand.Int64N(int64(delay)/4+1))
		}
		delay = min(delay*2, maxRetryDelay)
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(wait):
		}
	}
}

// postOnce also reports how long the server asked to wait, and whether trying
// again makes sense.
func postOnce(ctx context.Context, provider, url string, headers map[string]string,
	payload []byte) (data []byte, wait time.Duration, again bool, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return nil, 0, false, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, 0, true, fmt.Errorf("%s: %w", provider, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		detail, _ := io.ReadAll(io.LimitReader(resp.Body, 500))
		text := strings.TrimSpace(strings.ToValidUTF8(string(detail), ""))
		if text != "" {
			text = ": " + text
		}
		seconds, _ := strconv.ParseFloat(resp.Header.Get("Retry-After"), 64)
		switch code := resp.StatusCode; {
		case code == http.StatusRequestTimeout, code == http.StatusConflict,
			code == http.StatusTooManyRequests, code >= 500:
			again = true
		}
		return nil, time.Duration(min(seconds, 3600) * float64(time.Second)), again,
			fmt.Errorf("%s: HTTP %d%s", provider, resp.StatusCode, text)
	}
	if data, err = io.ReadAll(resp.Body); err != nil {
		return nil, 0, true, fmt.Errorf("%s: %w", provider, err)
	}
	return data, 0, false, nil
}

// ExternalEndpointError means memory text would leave this machine without the
// user having agreed.
type ExternalEndpointError struct{ Host string }

func (e *ExternalEndpointError) Error() string {
	return fmt.Sprintf("this would send memory text to %s, which is not "+
		"on this machine. Pass --accept-external-llm, or set allow_external = true "+
		"under [llm] in the config file, to agree", e.Host)
}

// EndpointIsLocal reports whether rawURL names this machine or an address on a
// private network.
//
// A host name other than localhost counts as external, since where it leads is
// for the resolver to decide.
func EndpointIsLocal(rawURL string) bool {
	host := hostOf(rawURL)
	if host == "" {
		return false
	}
	if host == "localhost" || host == "host.docker.internal" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	return addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast()
}

func hostOf(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

// RequireConsent returns an *ExternalEndpointError unless m is local or the
// user agreed to send text elsewhere.
func RequireConsent(m LLM, allowExternal bool) error {
	if allowExternal || EndpointIsLocal(m.Endpoint()) {
		return nil
	}
	host := hostOf(m.Endpoint())
	if host == "" {
		host = "an unknown host"
	}
	return &ExternalEndpointError{Host: host}
}
