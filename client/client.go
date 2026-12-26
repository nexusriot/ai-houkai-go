package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"time"
)

const (
	// DefaultBaseURL is where `houkai serve` listens unless told otherwise.
	DefaultBaseURL = "http://127.0.0.1:8077"
	// DefaultTimeout bounds one request, connecting and reading included.
	DefaultTimeout = 30 * time.Second

	// The headers that bind a request to a scope.
	OwnerHeader   = "X-Houkai-Owner"
	AgentHeader   = "X-Houkai-Agent"
	SessionHeader = "X-Houkai-Session"

	userAgent   = "ai-houkai-client"
	maxResponse = 256 << 20
	// A waiting GET /changes is given this much longer than the wait it asks for.
	waitSlack = 10 * time.Second
)

// Object is a JSON object as the server sent it.
type Object = map[string]any

// Client talks to one `houkai serve` process. It keeps no state between
// calls, and is safe for use by several goroutines.
type Client struct {
	base    string
	timeout time.Duration
	headers http.Header
	http    *http.Client
}

type config struct {
	token                 string
	owner, agent, session *string
	timeout               time.Duration
	trustEnv              bool
	transport             http.RoundTripper
}

// Option configures a Client.
type Option func(*config)

// WithToken sets the server's bearer token. "" is no token.
func WithToken(token string) Option { return func(c *config) { c.token = token } }

// WithTimeout bounds each request; it must be positive. A shorter deadline on
// the context of a call still applies.
func WithTimeout(d time.Duration) Option { return func(c *config) { c.timeout = d } }

// WithOwner binds every request to an owner, as the X-Houkai-Owner header does.
func WithOwner(id string) Option { return func(c *config) { c.owner = &id } }

// WithAgent binds every request to an agent (X-Houkai-Agent).
func WithAgent(id string) Option { return func(c *config) { c.agent = &id } }

// WithSession binds every request to a session (X-Houkai-Session).
func WithSession(id string) Option { return func(c *config) { c.session = &id } }

// WithTrustEnv uses the proxies named in the environment. They are not used
// otherwise: a memory server is usually on this machine or the private
// network.
func WithTrustEnv() Option { return func(c *config) { c.trustEnv = true } }

// WithTransport sends the requests through rt, for a custom TLS setup or a
// test. WithTrustEnv does not apply to it.
func WithTransport(rt http.RoundTripper) Option { return func(c *config) { c.transport = rt } }

// New returns a client for the server at baseURL; "" is DefaultBaseURL.
func New(baseURL string, opts ...Option) (*Client, error) {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	cfg := config{timeout: DefaultTimeout}
	for _, opt := range opts {
		opt(&cfg)
	}
	parts, err := url.Parse(baseURL)
	if err != nil || (parts.Scheme != "http" && parts.Scheme != "https") || parts.Host == "" {
		return nil, fmt.Errorf("client: base_url must be an http(s) address, got %q", baseURL)
	}
	if parts.RawQuery != "" || parts.ForceQuery || parts.Fragment != "" || strings.Contains(baseURL, "#") {
		return nil, errors.New("client: base_url must not carry a query or a fragment")
	}
	if cfg.timeout <= 0 {
		return nil, errors.New("client: timeout must be positive")
	}
	headers := http.Header{"Accept": {"application/json"}, "User-Agent": {userAgent}}
	if cfg.token != "" {
		if strings.ContainsAny(cfg.token, "\r\n") {
			return nil, errors.New("client: token must be a single line")
		}
		headers.Set("Authorization", "Bearer "+cfg.token)
	}
	for _, scope := range []struct {
		name, header string
		value        *string
	}{{"owner_id", OwnerHeader, cfg.owner}, {"agent_id", AgentHeader, cfg.agent},
		{"session_id", SessionHeader, cfg.session}} {
		if scope.value == nil {
			continue
		}
		if strings.TrimSpace(*scope.value) == "" || strings.ContainsAny(*scope.value, "\r\n") {
			return nil, fmt.Errorf("client: %s must be a non-empty single line", scope.name)
		}
		// As it is: net/http writes the bytes of the string, so a name in any
		// script reaches the server as the UTF-8 it reads.
		headers.Set(scope.header, *scope.value)
	}
	transport := cfg.transport
	if transport == nil {
		own := http.DefaultTransport.(*http.Transport).Clone()
		if !cfg.trustEnv {
			own.Proxy = nil
		}
		transport = own
	}
	return &Client{
		base:    strings.TrimRight(baseURL, "/"),
		timeout: cfg.timeout,
		headers: headers,
		http: &http.Client{
			Transport: transport,
			// A redirect would carry the token to wherever the answer pointed.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// BaseURL is the address the client was given, without a trailing slash.
func (c *Client) BaseURL() string { return c.base }

// String says where the client points, and never the token.
func (c *Client) String() string { return fmt.Sprintf("client.Client(%q)", c.base) }

// Do sends one request and decodes the answer into out. The methods of the
// client all come through here; use it directly for a route this package does
// not know yet.
//
// path starts with a slash and is sent as written. A nil value in query is
// left out; a bool is sent as true or false and a list joined with commas.
// body, when not nil, is sent as JSON. out may be nil (the answer is dropped),
// a *string (the answer as text, for one that is not JSON) or a pointer to
// anything encoding/json fills.
//
// It returns *Error for an error status and *ConnectionError when there is no
// answer.
func (c *Client) Do(ctx context.Context, method, path string, query map[string]any, body, out any) error {
	_, err := c.send(ctx, method, path, query, body, out, 0, nil)
	return err
}

// send is Do with a timeout of its own (0 for the client's) and a list of
// error statuses whose body is still the answer. It returns the status.
func (c *Client) send(ctx context.Context, method, path string, query map[string]any, body, out any,
	timeout time.Duration, accept []int) (int, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	target := c.base + path
	values, err := queryValues(query)
	if err != nil {
		return 0, err
	}
	full := target
	if len(values) > 0 {
		full += "?" + values.Encode()
	}
	var payload io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, fmt.Errorf("client: encode the body of %s %s: %w", method, path, err)
		}
		payload = bytes.NewReader(raw)
	}
	if timeout <= 0 {
		timeout = c.timeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, full, payload)
	if err != nil {
		return 0, fmt.Errorf("client: %s %s: %w", method, path, err)
	}
	for name, value := range c.headers {
		req.Header[name] = value
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		var wrapped *url.Error
		if errors.As(err, &wrapped) {
			err = wrapped.Err // the URL it names carries the query string
		}
		return 0, &ConnectionError{Method: method, URL: target, Err: err}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return 0, &ConnectionError{Method: method, URL: target, Err: err}
	}
	if len(raw) > maxResponse {
		return 0, &Error{Message: "the answer is larger than this client accepts"}
	}
	kind, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	isJSON := kind == "application/json"

	accepted := resp.StatusCode >= 200 && resp.StatusCode < 300
	for _, status := range accept {
		accepted = accepted || status == resp.StatusCode
	}
	if !accepted {
		// Whatever it is: an error page of a proxy in front is not JSON.
		var sent any = string(raw)
		if isJSON {
			var decoded any
			if json.Unmarshal(raw, &decoded) == nil {
				sent = decoded
			}
		}
		return resp.StatusCode, errorFrom(resp.StatusCode, sent)
	}
	if out == nil {
		return resp.StatusCode, nil
	}
	if text, ok := out.(*string); ok {
		*text = string(raw)
		return resp.StatusCode, nil
	}
	if !isJSON || json.Unmarshal(raw, out) != nil {
		return resp.StatusCode, &Error{Message: "the server's answer is not JSON", Body: clip(string(raw), 200)}
	}
	return resp.StatusCode, nil
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

// call sends the request of the method called name, by its entry in Routes.
// ids fill the {wildcards} of the path, in order.
func (c *Client) call(ctx context.Context, name string, ids []string, query, body map[string]any, out any) error {
	_, err := c.callWith(ctx, name, ids, query, body, out, 0, nil)
	return err
}

func (c *Client) callWith(ctx context.Context, name string, ids []string, query, body map[string]any, out any,
	timeout time.Duration, accept []int) (int, error) {
	method, path, err := expand(Routes[name], ids)
	if err != nil {
		return 0, err
	}
	var payload any
	if body != nil {
		payload = body
	}
	return c.send(ctx, method, path, query, payload, out, timeout, accept)
}

func expand(route string, ids []string) (method, path string, err error) {
	method, path, _ = strings.Cut(route, " ")
	for _, id := range ids {
		open, shut := strings.Index(path, "{"), strings.Index(path, "}")
		if open < 0 || shut < open {
			break
		}
		if id == "" {
			return "", "", fmt.Errorf("client: %s must be a non-empty string", path[open+1:shut])
		}
		path = path[:open] + url.PathEscape(id) + path[shut+1:]
	}
	return method, path, nil
}

// queryValues renders a query string: nil is left out, a bool is true or
// false, a list is joined with commas.
func queryValues(query map[string]any) (url.Values, error) {
	values := url.Values{}
	for name, value := range query {
		if value == nil {
			continue
		}
		text, err := queryValue(reflect.ValueOf(value))
		if err != nil {
			return nil, fmt.Errorf("client: %s: %w", name, err)
		}
		values.Set(name, text)
	}
	return values, nil
}

func queryValue(v reflect.Value) (string, error) {
	switch v.Kind() {
	case reflect.Slice, reflect.Array:
		parts := make([]string, v.Len())
		for i := range parts {
			part, err := queryValue(v.Index(i))
			if err != nil {
				return "", err
			}
			parts[i] = part
		}
		return strings.Join(parts, ","), nil
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return "", nil
		}
		return queryValue(v.Elem())
	case reflect.Map, reflect.Struct:
		return "", errors.New("cannot be sent in a query string")
	case reflect.Float32, reflect.Float64:
		// As JSON writes it: 60, not 6e+01.
		raw, err := json.Marshal(v.Interface())
		return string(raw), err
	}
	return fmt.Sprint(v.Interface()), nil
}

// fields turns an options struct (or a pointer to one, nil included) into the
// request's fields under their JSON names. What is not set is left out: a nil
// pointer, slice or map, an empty string, a zero number, a false bool. A
// pointer is the way to send a zero or a false, an empty non-nil list is sent
// as [], and the entries of Extra go along as they are, a nil as null. first
// holds the fields the route requires; an option of the same name wins.
func fields(first map[string]any, options any) map[string]any {
	out := map[string]any{}
	for name, value := range first {
		out[name] = value
	}
	if options != nil {
		collect(out, reflect.ValueOf(options))
	}
	return out
}

func collect(out map[string]any, v reflect.Value) {
	for v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return
		}
		v = v.Elem()
	}
	for i := 0; i < v.NumField(); i++ {
		field, value := v.Type().Field(i), v.Field(i)
		if field.Anonymous {
			collect(out, value)
			continue
		}
		name := field.Tag.Get("json")
		if name == "" || name == "-" || value.IsZero() {
			continue
		}
		out[name] = plain(value)
	}
	// Last, so that an option this package does not know (or knows under a
	// stricter type) can always be said.
	if extra := v.FieldByName("Extra"); extra.IsValid() && extra.Kind() == reflect.Map {
		for it := extra.MapRange(); it.Next(); {
			out[it.Key().String()] = it.Value().Interface()
		}
	}
}

// plain is a field's value as JSON takes it: structs of this package become
// objects of their set fields.
func plain(v reflect.Value) any {
	for v.Kind() == reflect.Pointer {
		v = v.Elem()
	}
	switch v.Kind() {
	case reflect.Struct:
		inner := map[string]any{}
		collect(inner, v)
		return inner
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Struct {
			list := make([]any, v.Len())
			for i := range list {
				list[i] = plain(v.Index(i))
			}
			return list
		}
	}
	return v.Interface()
}

// Ptr returns a pointer to v, for the options where a zero or a false has to
// be said: client.Ptr(false), client.Ptr(0.0).
func Ptr[T any](v T) *T { return &v }
