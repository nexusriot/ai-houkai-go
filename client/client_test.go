package client_test

import (
	"context"
	"encoding/json"
	"errors"
	"go/parser"
	"go/token"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/client"
)

// sent is one request as the echo server saw it.
type sent struct {
	Method  string            `json:"method"`
	Path    string            `json:"path"` // with the query string
	Headers map[string]string `json:"headers"`
	Body    map[string]any    `json:"body"`
}

// echo answers every request with what it was sent, or with reply when set.
type echo struct {
	*httptest.Server
	seen  []sent
	reply func(w http.ResponseWriter)
}

func newEcho(t *testing.T) *echo {
	t.Helper()
	e := &echo{}
	e.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record := sent{Method: r.Method, Path: r.URL.RequestURI(), Headers: map[string]string{}}
		for name := range r.Header {
			record.Headers[name] = r.Header.Get(name)
		}
		if raw, _ := io.ReadAll(r.Body); len(raw) > 0 {
			_ = json.Unmarshal(raw, &record.Body)
		}
		e.seen = append(e.seen, record)
		if e.reply != nil {
			e.reply(w)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(record)
	}))
	t.Cleanup(e.Close)
	return e
}

func (e *echo) last(t *testing.T) sent {
	t.Helper()
	if len(e.seen) == 0 {
		t.Fatal("no request reached the server")
	}
	return e.seen[len(e.seen)-1]
}

func answer(status int, contentType, body string, headers ...string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.Header().Set("Content-Type", contentType)
		for i := 0; i+1 < len(headers); i += 2 {
			w.Header().Set(headers[i], headers[i+1])
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func mustNew(t *testing.T, base string, opts ...client.Option) *client.Client {
	t.Helper()
	c, err := client.New(base, opts...)
	if err != nil {
		t.Fatalf("New(%q): %v", base, err)
	}
	return c
}

var ctx = context.Background()

func TestWhatIsSent(t *testing.T) {
	e := newEcho(t)
	c := mustNew(t, e.URL+"/", client.WithToken("tok"), client.WithOwner("alice"),
		client.WithAgent("a1"), client.WithSession("s1"))
	_, err := c.Edit(ctx, "id with/slash ?", &client.EditOptions{
		Tags: []string{"a"}, Extra: map[string]any{"expires_at": nil}})
	if err != nil {
		t.Fatal(err)
	}
	got := e.last(t)
	if got.Method != "PATCH" || got.Path != "/memories/id%20with%2Fslash%20%3F" {
		t.Errorf("sent %s %s", got.Method, got.Path)
	}
	want := map[string]any{"expires_at": nil, "tags": []any{"a"}}
	if !reflect.DeepEqual(got.Body, want) {
		t.Errorf("body = %v, want %v (a null is sent as given)", got.Body, want)
	}
	for name, value := range map[string]string{
		"Authorization": "Bearer tok", "X-Houkai-Owner": "alice", "X-Houkai-Agent": "a1",
		"X-Houkai-Session": "s1", "Content-Type": "application/json", "Accept": "application/json",
	} {
		if got.Headers[name] != value {
			t.Errorf("header %s = %q, want %q", name, got.Headers[name], value)
		}
	}
}

func TestAScopeNameInAnyScript(t *testing.T) {
	e := newEcho(t)
	for _, owner := range []string{"Zoë", "ユーザー", "plain"} {
		if _, err := mustNew(t, e.URL, client.WithOwner(owner)).Stats(ctx); err != nil {
			t.Fatal(err)
		}
		if got := e.last(t).Headers["X-Houkai-Owner"]; got != owner {
			t.Errorf("owner arrived as %q, want the UTF-8 of %q", got, owner)
		}
	}
}

func TestAQueryString(t *testing.T) {
	e := newEcho(t)
	_, err := mustNew(t, e.URL).RecallGet(ctx, "a b&c", &client.RecallOptions{
		K: 3, Explain: true, Touch: client.Ptr(false), ExcludeTags: []string{"x", "y"}})
	if err != nil {
		t.Fatal(err)
	}
	got := e.last(t)
	// url.Values sorts the names; the server reads them in any order.
	if want := "/recall?exclude_tags=x%2Cy&explain=true&k=3&query=a+b%26c&touch=false"; got.Path != want {
		t.Errorf("path = %s\nwant   %s", got.Path, want)
	}
	if got.Body != nil || got.Headers["Content-Type"] != "" || got.Headers["Authorization"] != "" {
		t.Errorf("a GET without a token carried %v / %v", got.Body, got.Headers)
	}
	if _, err := mustNew(t, e.URL).RecallGet(ctx, "q", &client.RecallOptions{Expand: &client.Expand{Depth: 2}}); err == nil ||
		!strings.Contains(err.Error(), "expand") {
		t.Errorf("an object in a query string: err = %v, want a refusal naming expand", err)
	}
}

func TestOptionalArgumentsLeftOutAreNotSent(t *testing.T) {
	e := newEcho(t)
	c := mustNew(t, e.URL)
	body := func(_ any, err error) map[string]any {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return e.last(t).Body
	}
	for name, tc := range map[string]struct{ got, want map[string]any }{
		"link":     {body(c.Link(ctx, "a", "b", "")), map[string]any{"src_id": "a", "dst_id": "b"}},
		"backup":   {body(c.Backup(ctx, nil)), map[string]any{}},
		"erase":    {body(c.EraseScope(ctx, &client.EraseOptions{OwnerID: "alice"})), map[string]any{"owner_id": "alice", "apply": false}},
		"remember": {body(c.Remember(ctx, "x", &client.RememberOptions{})), map[string]any{"text": "x"}},
		"zero said": {body(c.Remember(ctx, "x", &client.RememberOptions{Importance: client.Ptr(0.0), Tags: []string{}})),
			map[string]any{"text": "x", "importance": 0.0, "tags": []any{}}},
		"batch": {body(c.RememberMany(ctx, []client.RememberItem{{Text: "a"}, {Text: "b", RememberOptions: client.RememberOptions{Pinned: true}}}, nil)),
			map[string]any{"items": []any{map[string]any{"text": "a"}, map[string]any{"text": "b", "pinned": true}}}},
		"checkpoint": {body(c.Checkpoint(ctx, nil, &client.CheckpointOptions{Diary: &client.DiaryEntry{Agent: "x", Entry: "day"}})),
			map[string]any{"items": []any{}, "diary": map[string]any{"agent": "x", "entry": "day"}}},
		"pack": {body(c.RecallPack(ctx, "q", &client.PackOptions{Header: client.Ptr(""), Expand: &client.Expand{Rels: []string{"refines"}}})),
			map[string]any{"query": "q", "header": "", "expand": map[string]any{"rels": []any{"refines"}}}},
	} {
		if !reflect.DeepEqual(tc.got, tc.want) {
			t.Errorf("%s: body = %v, want %v", name, tc.got, tc.want)
		}
	}
	if _, err := c.ListRecent(ctx, nil); err != nil || e.last(t).Path != "/memories" {
		t.Errorf("list_recent went to %s (%v)", e.last(t).Path, err)
	}
	if _, err := c.Metrics(ctx, ""); err != nil || e.last(t).Path != "/metrics" {
		t.Errorf("metrics went to %s (%v)", e.last(t).Path, err)
	}
}

func TestAnyOtherFieldIsPassedOn(t *testing.T) {
	e := newEcho(t)
	_, err := mustNew(t, e.URL).Remember(ctx, "x", &client.RememberOptions{
		Extra: map[string]any{"an_option_from_next_year": 7}})
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]any{"text": "x", "an_option_from_next_year": 7.0}; !reflect.DeepEqual(e.last(t).Body, want) {
		t.Errorf("body = %v, want %v", e.last(t).Body, want)
	}
}

func TestARouteItDoesNotKnow(t *testing.T) {
	e := newEcho(t)
	var got sent
	err := mustNew(t, e.URL).Do(ctx, "POST", "/next/year", map[string]any{"b": 2, "gone": nil},
		map[string]any{"a": 1}, &got)
	if err != nil {
		t.Fatal(err)
	}
	if got.Method != "POST" || got.Path != "/next/year?b=2" || !reflect.DeepEqual(got.Body, map[string]any{"a": 1.0}) {
		t.Errorf("sent %+v", got)
	}
}

// deadlines records how long each request was given.
type deadlines struct {
	next http.RoundTripper
	left []time.Duration
}

func (d *deadlines) RoundTrip(r *http.Request) (*http.Response, error) {
	at, _ := r.Context().Deadline()
	d.left = append(d.left, time.Until(at).Round(time.Second))
	return d.next.RoundTrip(r)
}

func TestWaitingForChangesOutlastsTheWait(t *testing.T) {
	e := newEcho(t)
	seen := &deadlines{next: http.DefaultTransport}
	c := mustNew(t, e.URL, client.WithTimeout(5*time.Second), client.WithTransport(seen))
	if _, err := c.Changes(ctx, 7, &client.ChangesOptions{Wait: 60}); err != nil {
		t.Fatal(err)
	}
	if got := e.last(t).Path; got != "/changes?since=7&wait=60" {
		t.Errorf("path = %s", got)
	}
	if _, err := c.Changes(ctx, 7, nil); err != nil {
		t.Fatal(err)
	}
	if want := []time.Duration{70 * time.Second, 5 * time.Second}; !reflect.DeepEqual(seen.left, want) {
		t.Errorf("the requests were given %v, want %v", seen.left, want)
	}
	// The caller's own deadline is not stretched.
	short, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if _, err := c.Changes(short, 7, &client.ChangesOptions{Wait: 60}); err != nil {
		t.Fatal(err)
	}
	if got := seen.left[2]; got != 2*time.Second {
		t.Errorf("under a 2s context the request was given %v", got)
	}
}

func TestAnAddressItCannotUse(t *testing.T) {
	for _, bad := range []string{"ftp://x", "localhost:8765", "http://", "http://h?q=1", "http://h#f", "://"} {
		if _, err := client.New(bad); err == nil || !strings.Contains(err.Error(), "base_url") {
			t.Errorf("New(%q): err = %v, want one naming base_url", bad, err)
		}
	}
	if c := mustNew(t, ""); c.BaseURL() != client.DefaultBaseURL {
		t.Errorf("the default address is %s", c.BaseURL())
	}
}

func TestOtherArgumentsItRefuses(t *testing.T) {
	for name, opt := range map[string]client.Option{
		"timeout 0": client.WithTimeout(0), "timeout < 0": client.WithTimeout(-time.Second),
		"token": client.WithToken("a\nb"), "owner": client.WithOwner(" "),
		"agent": client.WithAgent("a\r\nX-Evil: 1"), "session": client.WithSession(""),
	} {
		if _, err := client.New("http://127.0.0.1:1", opt); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	c := mustNew(t, "http://127.0.0.1:1")
	if _, err := c.Get(ctx, ""); err == nil || !strings.Contains(err.Error(), "non-empty") {
		t.Errorf("Get(\"\"): %v, want a refusal before anything is sent", err)
	}
}

func TestItSaysWhereItPoints(t *testing.T) {
	c := mustNew(t, "http://h:1/base/", client.WithToken("secret"))
	if got := c.String(); got != `client.Client("http://h:1/base")` {
		t.Errorf("String() = %s", got)
	}
}

func TestTheServersErrorFields(t *testing.T) {
	e := newEcho(t)
	c := mustNew(t, e.URL)
	as := func(err error) *client.Error {
		t.Helper()
		var got *client.Error
		if !errors.As(err, &got) {
			t.Fatalf("err = %v (%T), want *client.Error", err, err)
		}
		return got
	}

	e.reply = answer(507, "application/json",
		`{"error": "the store is full: 10 of 10 memories", "code": "quota_exceeded", "used": 10, "max": 10}`)
	_, err := c.Remember(ctx, "x", nil)
	full := as(err)
	if full.Status != 507 || full.Code != "quota_exceeded" || full.Used == nil || *full.Used != 10 ||
		full.Max == nil || *full.Max != 10 || !client.IsQuotaExceeded(err) {
		t.Errorf("a full store: %+v", full)
	}
	if got := err.Error(); got != "507: the store is full: 10 of 10 memories" {
		t.Errorf("Error() = %q", got)
	}

	e.reply = answer(403, "application/json",
		`{"error": "remember is not available: this server is read-only", "code": "read_only", "hint": "restart it"}`)
	_, err = c.Remember(ctx, "x", nil)
	if ro := as(err); ro.Code != "read_only" || ro.Hint != "restart it" || !client.IsReadOnly(err) || ro.Used != nil {
		t.Errorf("a read-only server: %+v", ro)
	}
	e.reply = answer(409, "application/json",
		`{"error": "this store is read-only; reopen it without read-only mode to change it"}`)
	if _, err = c.CompactJournal(ctx, nil); !client.IsReadOnly(err) || as(err).Status != 409 {
		t.Errorf("the store's own refusal: %v", err)
	}
	e.reply = answer(409, "application/json", `{"stored": false, "conflicts": [{"kind": "duplicate"}]}`)
	_, err = c.Remember(ctx, "x", nil)
	if conflict := as(err); client.IsReadOnly(err) || conflict.Message != "Conflict" ||
		conflict.Body.(map[string]any)["conflicts"] == nil {
		t.Errorf("a refused write: %+v", conflict)
	}

	e.reply = answer(500, "application/json", `{"error": "internal server error", "request_id": "ab12cd34ef56"}`)
	_, err = c.Stats(ctx)
	if internal := as(err); internal.RequestID != "ab12cd34ef56" || internal.Message != "internal server error" {
		t.Errorf("an internal error: %+v", internal)
	}

	e.reply = answer(503, "application/json", `{"error": "a backup is running", "code": "busy"}`)
	if _, err = c.Backup(ctx, nil); as(err).Code != "busy" {
		t.Errorf("a busy store: %v", err)
	}
	e.reply = answer(404, "application/json", `{"error": "memory not found"}`)
	if _, err = c.Forget(ctx, "nobody"); !client.IsNotFound(err) || client.IsUnauthorized(err) {
		t.Errorf("a missing memory: %v", err)
	}
	if mem, err := c.Get(ctx, "nobody"); mem != nil || err != nil {
		t.Errorf("Get of a missing memory = %v, %v; want nil, nil", mem, err)
	}
	if client.IsNotFound(errors.New("other")) || client.IsQuotaExceeded(nil) {
		t.Error("an error that is not the server's was taken for one")
	}
}

func TestARedirectIsNotFollowed(t *testing.T) {
	e := newEcho(t)
	e.reply = answer(302, "text/plain", "", "Location", "http://127.0.0.1:9/elsewhere")
	_, err := mustNew(t, e.URL, client.WithToken("tok")).Stats(ctx)
	var got *client.Error
	if !errors.As(err, &got) || got.Status != 302 || len(e.seen) != 1 {
		t.Errorf("err = %v after %d requests, want a 302 after one", err, len(e.seen))
	}
}

func TestAnAnswerThatIsNotJSON(t *testing.T) {
	e := newEcho(t)
	c := mustNew(t, e.URL)
	e.reply = answer(200, "application/json", "<html>")
	if _, err := c.Stats(ctx); err == nil || !strings.Contains(err.Error(), "not JSON") {
		t.Errorf("err = %v, want one saying not JSON", err)
	}
	e.reply = answer(502, "text/html", "<html>bad gateway</html>")
	_, err := c.Stats(ctx)
	var got *client.Error
	if !errors.As(err, &got) || got.Status != 502 || !strings.Contains(got.Body.(string), "bad gateway") ||
		got.Message != "Bad Gateway" {
		t.Errorf("a proxy's error page: %+v", got)
	}
}

func TestNotReadyIsAnAnswer(t *testing.T) {
	e := newEcho(t)
	c := mustNew(t, e.URL)
	e.reply = answer(503, "application/json", `{"ready": false, "checks": {"embedder": {"ok": false}}}`)
	rep, err := c.Ready(ctx)
	if err != nil || rep.Ready || rep.Checks["embedder"].OK {
		t.Errorf("Ready() = %+v, %v", rep, err)
	}
	if _, err := c.Stats(ctx); err == nil {
		t.Error("a 503 from another route is an error")
	}
}

func TestMetricsInBothFormats(t *testing.T) {
	e := newEcho(t)
	c := mustNew(t, e.URL)
	e.reply = answer(200, "text/plain; version=0.0.4; charset=utf-8", "# HELP x\nx 1\n")
	m, err := c.Metrics(ctx, "prometheus")
	if err != nil || !strings.HasPrefix(m.Text, "# HELP") || m.Values != nil {
		t.Errorf("prometheus: %+v, %v", m, err)
	}
	if got := e.last(t).Path; got != "/metrics?format=prometheus" {
		t.Errorf("path = %s", got)
	}
	e.reply = answer(200, "application/json", `{"recall": {"count": 2}}`)
	m, err = c.Metrics(ctx, "json")
	if err != nil || m.Text != "" || m.Values["recall"] == nil {
		t.Errorf("json: %+v, %v", m, err)
	}
}

func TestNobodyThere(t *testing.T) {
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	probe.Close()
	_, err = mustNew(t, "http://"+addr, client.WithTimeout(2*time.Second)).Health(ctx)
	var gone *client.ConnectionError
	if !errors.As(err, &gone) {
		t.Fatalf("err = %v (%T), want *client.ConnectionError", err, err)
	}
	if !strings.Contains(err.Error(), "GET http://"+addr+"/health") {
		t.Errorf("it does not say what it asked for: %v", err)
	}
	var answered *client.Error
	if errors.As(err, &answered) {
		t.Error("no answer was taken for an answer")
	}
}

func TestNoAnswerInTime(t *testing.T) {
	silent, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	base := "http://" + silent.Addr().String()
	_, err = mustNew(t, base, client.WithTimeout(300*time.Millisecond)).Health(ctx)
	var gone *client.ConnectionError
	if !errors.As(err, &gone) || !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v, want a ConnectionError wrapping DeadlineExceeded", err)
	}
	// The query string may hold what was asked for; the error does not.
	_, err = mustNew(t, base, client.WithTimeout(100*time.Millisecond)).RecallGet(ctx, "a private question", nil)
	if err == nil || strings.Contains(err.Error(), "private") {
		t.Errorf("the error repeats the query: %v", err)
	}
	stopped, cancel := context.WithCancel(ctx)
	cancel()
	if _, err = mustNew(t, base).Health(stopped); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancelled call: %v", err)
	}
}

func TestAnAnswerThatIsNotHTTP(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			return
		}
		buf := make([]byte, 65536)
		_, _ = conn.Read(buf)
		_, _ = conn.Write([]byte("this is not http\r\n\r\n"))
		conn.Close()
	}()
	_, err = mustNew(t, "http://"+listener.Addr().String(), client.WithTimeout(5*time.Second)).Stats(ctx)
	var gone *client.ConnectionError
	if !errors.As(err, &gone) {
		t.Errorf("err = %v (%T), want *client.ConnectionError", err, err)
	}
}

// The package is for programs that only talk to a server: it must link
// nothing of the store. Every import is of the standard library.
func TestItNeedsNothingButTheStandardLibrary(t *testing.T) {
	pkgs, err := parser.ParseDir(token.NewFileSet(), ".", nil, parser.ImportsOnly)
	if err != nil {
		t.Fatal(err)
	}
	files := 0
	for name, pkg := range pkgs {
		if name != "client" {
			continue // the tests may import what they like
		}
		for path, file := range pkg.Files {
			files++
			for _, spec := range file.Imports {
				imported, _ := strconv.Unquote(spec.Path.Value)
				if first, _, _ := strings.Cut(imported, "/"); strings.Contains(first, ".") {
					t.Errorf("%s imports %s; the client stands on the standard library alone", path, imported)
				}
			}
		}
	}
	if files == 0 {
		t.Fatal("found no file of the package to check")
	}
}

func TestItsRouteTableNamesRealPaths(t *testing.T) {
	name := regexp.MustCompile(`^[A-Z][A-Za-z]+$`)
	route := regexp.MustCompile(`^(GET|POST|PATCH|DELETE) /[a-z_/{}]+$`)
	seen := map[string]string{}
	for method, entry := range client.Routes {
		if !name.MatchString(method) || !route.MatchString(entry) {
			t.Errorf("%s: %q", method, entry)
		}
		if other, dup := seen[entry]; dup {
			t.Errorf("%s and %s both call %s", method, other, entry)
		}
		seen[entry] = method
	}
}
