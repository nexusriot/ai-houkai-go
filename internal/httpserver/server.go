// Package httpserver exposes a MemoryStore over a small JSON HTTP/REST API,
// for clients that cannot speak MCP — web apps, shell scripts, automation
// tools, non-MCP agents.
//
// Routes (all JSON in / JSON out):
//
//	GET    /health                         liveness + memory count (skips auth)
//	GET    /ready                           readiness — backend + embedder probe, 200/503 (skips auth)
//	GET    /stats                          store statistics
//	GET    /metrics                        runtime counters + recall latency
//	GET    /memories?limit=&include_superseded=&include_expired=
//	                                       recent memories (list_recent)
//	POST   /memories                       store a memory (remember; ttl_seconds/expires_at)
//	GET    /memories/{id}                  fetch one memory
//	PATCH  /memories/{id}                  edit fields in place (journaled; expires_at)
//	DELETE /memories/{id}                  forget one memory
//	GET    /memories/{id}/neighbors?rel=&direction=&depth=
//	                                       linked memories
//	GET    /memories/{id}/history          journaled timeline of one memory
//	GET    /memories/{id}/at?ts=           reconstruct one memory as of a past time
//	GET    /state_at?ts=                   reconstruct all live memories as of a past time
//	POST   /purge_expired  {dry_run?}      hard-delete memories whose TTL passed
//	GET    /recall?query=&k=&type=&tag=&min_importance=&source=&since=&until=&mode=&include_expired=&explain=
//	POST   /recall                         same, via JSON body
//	POST   /recall_pack                    token-budgeted context block
//	POST   /auto_context                   fan-out context block for a task
//	POST   /links        {src_id,dst_id,rel?}      add a directed link
//	POST   /unlink       {src_id,dst_id,rel?}      remove link(s)
//	POST   /supersede    {old_id,new_id}           soft-delete + supersede link
//	POST   /restore      {memory_id}               clear a supersede (un-soft-delete)
//	POST   /conflicts    {memory_id?,threshold?}   duplicate / contradiction scan
//	POST   /subgraph     {memory_ids,depth?}       link graph reachable from ids
//	POST   /undo         {ts?,memory_id?}          reverse a journaled mutation
//	POST   /nuke         {confirm}                 delete every memory (guarded)
//	GET    /journal?n=&op=&since=                  audit-journal tail
//	POST   /export       {path,…}                  write a .ahkai archive (server-side path)
//	POST   /import       {path,on_conflict?,…}     read a .ahkai archive (server-side path)
//	POST   /merge        {target_id,other_id,…}    fold one memory into another
//	GET    /memories/{id}/versions                 past text states from the journal
//	GET    /tags?include_superseded=               tag usage counts
//	POST   /tags/rename  {old,new}                 rename a tag collection-wide
//	POST   /tags/merge   {sources,into}            fold several tags into one
//	DELETE /tags/{tag}                             strip a tag from every memory
//	POST   /find_path    {from_id,to_id,max_depth?} shortest undirected link path
//	POST   /trash        {memory_id}               soft-delete (recoverable)
//	GET    /trash                                  list soft-deleted memories
//	POST   /trash/restore {memory_id}              bring one back
//	POST   /trash/purge  {memory_id?, older_than_days?}  permanently drop (irreversible)
//	POST   /ingest       {text,source,…}           file or refresh a long text (reads no file)
//	GET    /sources?prefix=                        what has been ingested
//	POST   /sources/forget {source,dry_run?,hard?} remove one source's memories (dry run by default)
//	POST   /checkpoint   {items,diary?,…}          several memories and a diary entry in one call
//	POST   /diary        {agent,entry,…}           append a diary entry
//	GET    /diary?agent=&last_n=&project=&since=   an agent's latest entries
//	GET    /wakeup?token_budget=&project=&min_trust=  start-of-session context
//	GET    /spool                                  the client hooks' queue
//	POST   /links/suggest {max_links?,max_per_memory?}  propose links between memories sharing names
//	POST   /links/apply  {plan,force?}             create the links of such a plan
//	POST   /facts        {subject,predicate,object,…}  state a fact; ends the value it replaces
//	POST   /facts/retract {subject,predicate,object?,ended?}  end a fact without a successor
//	GET    /facts?subject=&predicate=&as_of=&include_history=&min_trust=  facts that hold
//	GET    /facts/timeline?subject=&limit=         everything recorded about a subject
//
// Optional bearer-token auth: pass a token (or set AI_HOUKAI_HTTP_TOKEN) and
// every request must carry "Authorization: Bearer <token>". /health and /ready
// stay reachable so liveness/readiness probes work without the secret.
// /export and /import (which read/write server-side paths) additionally
// require a token to be configured at all; a tokenless server refuses them.
//
// Over a read-only store every route that changes something answers 403 with
// code "read_only".
package httpserver

import (
	"bytes"
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/nexusriot/ai-houkai-go/internal/capabilities"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/sanitize"
	"github.com/nexusriot/ai-houkai-go/internal/timeparse"
)

const maxBody = 4 << 20 // 4 MiB cap on request bodies

// httpError short-circuits a handler with a specific status + message.
type httpError struct {
	status int
	msg    string
}

func (e *httpError) Error() string { return e.msg }

func errStatus(status int, format string, args ...any) *httpError {
	return &httpError{status: status, msg: fmt.Sprintf(format, args...)}
}

// Server wraps a MemoryStore with the HTTP routing table and optional auth.
type Server struct {
	// store is the store of the request being served: the server's own,
	// narrowed to the scope the request names (scope.go). It is read and set
	// only under storeMu; what runs outside the lock uses whole.
	store *memory.MemoryStore
	// whole is the store the server was started with.
	whole      *memory.MemoryStore
	path       string
	collection string
	token      string

	// storeMu serialises every store call. Handlers run on separate goroutines,
	// and store operations like Recall's access-count bump, Link, and Supersede
	// are read-modify-write against the backend — concurrent handlers would
	// clobber each other's metadata writes. Mirrors the Python HTTP server's
	// store_lock, held tightly around just the store call (not the response
	// write). Serve is the store's only in-process user, so this is sufficient.
	storeMu sync.Mutex

	// afterCall, when set, runs after every store call, still under storeMu.
	afterCall func(context.Context)
}

// New builds a Server. path/collection are reported by /health and /stats;
// token (when non-empty) gates every route except /health and /ready.
func New(store *memory.MemoryStore, path, collection, token string) *Server {
	return &Server{store: store, whole: store, path: path, collection: collection, token: token}
}

// Handler returns the routed http.Handler with auth + panic recovery applied.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", s.wrapUnlocked(s.health))
	mux.HandleFunc("GET /ready", s.wrapUnlocked(s.ready))
	mux.HandleFunc("GET /stats", s.wrap(s.stats))
	mux.HandleFunc("GET /metrics", s.wrap(s.metrics))
	mux.HandleFunc("GET /memories", s.wrap(s.list))
	mux.HandleFunc("POST /memories", s.wrap(s.remember))
	mux.HandleFunc("POST /memories/batch", s.wrap(s.rememberMany))
	mux.HandleFunc("GET /memories/{id}", s.wrap(s.getOne))
	mux.HandleFunc("PATCH /memories/{id}", s.wrap(s.edit))
	mux.HandleFunc("DELETE /memories/{id}", s.wrap(s.forget))
	mux.HandleFunc("GET /memories/{id}/neighbors", s.wrap(s.neighbors))
	mux.HandleFunc("GET /memories/{id}/history", s.wrap(s.history))
	mux.HandleFunc("GET /memories/{id}/at", s.wrap(s.getAt))
	mux.HandleFunc("GET /state_at", s.wrap(s.stateAt))
	mux.HandleFunc("POST /purge_expired", s.wrap(s.purgeExpired))
	mux.HandleFunc("GET /recall", s.wrap(s.recall))
	mux.HandleFunc("POST /recall", s.wrap(s.recall))
	mux.HandleFunc("POST /recall_pack", s.wrap(s.recallPack))
	mux.HandleFunc("POST /auto_context", s.wrap(s.autoContext))
	mux.HandleFunc("POST /links", s.wrap(s.link))
	mux.HandleFunc("POST /unlink", s.wrap(s.unlink))
	mux.HandleFunc("POST /supersede", s.wrap(s.supersede))
	mux.HandleFunc("POST /restore", s.wrap(s.restore))
	mux.HandleFunc("POST /conflicts", s.wrap(s.conflicts))
	mux.HandleFunc("POST /subgraph", s.wrap(s.subgraph))
	mux.HandleFunc("POST /undo", s.wrap(s.undo))
	mux.HandleFunc("POST /nuke", s.wrap(s.nuke))
	mux.HandleFunc("GET /journal", s.wrap(s.journalTail))
	mux.HandleFunc("POST /export", s.wrap(s.export))
	mux.HandleFunc("POST /import", s.wrap(s.importArchive))
	mux.HandleFunc("POST /merge", s.wrap(s.merge))
	mux.HandleFunc("GET /memories/{id}/versions", s.wrap(s.versions))
	mux.HandleFunc("GET /tags", s.wrap(s.tags))
	mux.HandleFunc("POST /tags/rename", s.wrap(s.renameTag))
	mux.HandleFunc("POST /tags/merge", s.wrap(s.mergeTags))
	mux.HandleFunc("DELETE /tags/{tag}", s.wrap(s.deleteTag))
	mux.HandleFunc("POST /find_path", s.wrap(s.findPath))
	mux.HandleFunc("POST /trash", s.wrap(s.trash))
	mux.HandleFunc("GET /trash", s.wrap(s.trashList))
	mux.HandleFunc("POST /trash/restore", s.wrap(s.trashRestore))
	mux.HandleFunc("POST /trash/purge", s.wrap(s.trashPurge))
	s.sourceRoutes(mux)
	for _, add := range extraRoutes {
		add(s, mux)
	}
	return s.middleware(mux)
}

// extraRoutes are routes registered by the file that defines them (from an
// init function), so adding one touches no shared list.
var extraRoutes []func(*Server, *http.ServeMux)

// registerRoutes adds a group of routes to every Handler.
func registerRoutes(add func(*Server, *http.ServeMux)) { extraRoutes = append(extraRoutes, add) }

// ListenAndServe binds host:port and serves until ctx is cancelled.
func (s *Server) ListenAndServe(ctx context.Context, host string, port int) error {
	srv := s.newHTTPServer(net.JoinHostPort(host, strconv.Itoa(port)))
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		shutCtx, cancel := context.WithTimeout(context.Background(), shutdownGrace)
		defer cancel()
		if srv.Shutdown(shutCtx) != nil {
			_ = srv.Close() // cancels the requests still running
		}
	}()
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	// ListenAndServe returns as soon as the shutdown BEGINS. The caller exits
	// next, so wait for the requests in progress, and for the store.
	<-stopped
	s.storeMu.Lock()
	defer s.storeMu.Unlock()
	return nil
}

// shutdownGrace is how long requests in progress may take to finish.
const shutdownGrace = 15 * time.Second

// newHTTPServer builds the http.Server with every timeout set. With only
// ReadHeaderTimeout, a client that sent headers and then trickled (or never
// sent) its body held a connection — and formerly the store lock — forever.
// WriteTimeout bounds the whole request (handler included), so it is generous
// enough for a large import or export.
func (s *Server) newHTTPServer(addr string) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      10 * time.Minute,
		IdleTimeout:       120 * time.Second,
	}
}

const (
	errBrowserDenied = "cross-origin browser requests are refused; call the API from a " +
		"non-browser client (no Origin header)"
	errHostDenied = "Host header must be an IP address or localhost when no auth token is " +
		"configured (DNS-rebinding protection)"
)

// originAllowed: browsers attach Origin to every cross-origin fetch/XHR and to
// every non-GET request; API clients (curl, SDKs, agents) do not. A text/plain
// "simple" POST needs no CORS preflight, so without this check any web page
// the user visits could drive /nuke or /trash/purge on a loopback server.
func originAllowed(r *http.Request) bool {
	return r.Header.Get("Origin") == ""
}

// hostAllowed rejects DNS rebinding: a hostile domain re-resolved to
// 127.0.0.1 gives a page same-origin access, but its Host header still carries
// the hostile name. Tokenless servers accept only IP literals and localhost;
// with a token configured a rebinding page cannot authenticate anyway.
func hostAllowed(host, token string) bool {
	if token != "" || host == "" {
		return true
	}
	name := strings.TrimSpace(host)
	if strings.HasPrefix(name, "[") { // [::1]:8077
		name = strings.TrimPrefix(name, "[")
		if i := strings.Index(name, "]"); i >= 0 {
			name = name[:i]
		}
	} else if strings.Count(name, ":") == 1 { // 127.0.0.1:8077 / localhost:8077
		name = name[:strings.Index(name, ":")]
	}
	name = strings.ToLower(strings.TrimRight(name, "."))
	if name == "localhost" || strings.HasSuffix(name, ".localhost") {
		return true
	}
	return net.ParseIP(name) != nil
}

// middleware applies optional bearer-token auth, turns any panic into a 500 so
// a single bad request never takes the server down, and normalises ServeMux's
// built-in plain-text 404/405 responses into the JSON error envelope.
func (s *Server) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				writeJSON(w, 500, internalError(r, fmt.Sprintf("panic: %v", rec)))
			}
		}()
		// Order matters: browser and rebinding refusals come before auth, so
		// a hostile page learns nothing from a 401-vs-200 difference.
		if !originAllowed(r) {
			writeJSON(w, 403, map[string]any{"error": errBrowserDenied})
			return
		}
		if !hostAllowed(r.Host, s.token) {
			writeJSON(w, 403, map[string]any{"error": errHostDenied})
			return
		}
		if !s.authorized(r) {
			writeJSON(w, 401, map[string]any{"error": "unauthorized"})
			return
		}
		cw := &captureWriter{ResponseWriter: w}
		next.ServeHTTP(cw, r)
		cw.finish()
	})
}

// captureWriter buffers the response so the router's default non-JSON error
// pages (404/405) can be re-rendered as JSON. Handlers that already emit JSON
// pass straight through.
type captureWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	json        bool
	buf         []byte
}

func (c *captureWriter) WriteHeader(status int) {
	if c.wroteHeader {
		return
	}
	c.wroteHeader = true
	c.status = status
	c.json = passesThrough(c.Header().Get("Content-Type"))
	if c.json {
		c.ResponseWriter.WriteHeader(status)
	}
}

func (c *captureWriter) Write(b []byte) (int, error) {
	if !c.wroteHeader {
		c.WriteHeader(http.StatusOK)
	}
	if c.json {
		return c.ResponseWriter.Write(b)
	}
	c.buf = append(c.buf, b...)
	return len(b), nil
}

// finish flushes a buffered non-JSON response (a ServeMux default error page)
// as a JSON envelope.
func (c *captureWriter) finish() {
	if c.json || !c.wroteHeader {
		return
	}
	msg := strings.TrimSpace(string(c.buf))
	if msg == "" {
		msg = http.StatusText(c.status)
	}
	writeJSON(c.ResponseWriter, c.status, map[string]any{"error": msg})
}

func (s *Server) authorized(r *http.Request) bool {
	if s.token == "" || r.URL.Path == "/health" || r.URL.Path == "/ready" {
		return true
	}
	// Constant-time: a byte-by-byte == leaks how much of a guess matched.
	got := []byte(r.Header.Get("Authorization"))
	want := []byte("Bearer " + s.token)
	return subtle.ConstantTimeCompare(got, want) == 1
}

// wrap adapts a (status, payload, error) handler to http.HandlerFunc, rendering
// *httpError with its status and any other error as a 500.
type apiFunc func(r *http.Request) (int, any, error)

func (s *Server) wrap(fn apiFunc) http.HandlerFunc { return s.serve(fn, s.callLocked) }

// wrapUnlocked is wrap for the probes: waiting for the store lock behind a
// slow embedder, they would report a working server as dead.
func (s *Server) wrapUnlocked(fn apiFunc) http.HandlerFunc {
	return s.serve(fn, func(fn apiFunc, r *http.Request) (int, any, error) { return fn(r) })
}

func (s *Server) serve(fn apiFunc, call func(apiFunc, *http.Request) (int, any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if c, ok := capabilities.ForRoute(r.Pattern); ok {
			if refused := capabilities.Refuse(c, s.whole.ReadOnly(), capabilities.ProfileFull); refused != nil {
				writeJSON(w, 403, refused)
				return
			}
		}
		// Read the body BEFORE taking storeMu: a client that sends headers and
		// then stalls its body must only tie up its own goroutine, not every
		// other request waiting on the store lock.
		bufferBody(r)
		status, payload, err := call(fn, r)
		if err != nil {
			var he *httpError
			if errors.As(err, &he) {
				writeJSON(w, he.status, map[string]any{"error": he.msg})
				return
			}
			// A full store: nothing is wrong with the request.
			if full, ok := memory.AsQuotaExceeded(err); ok {
				writeJSON(w, 507, full.ToDict())
				return
			}
			// Somebody holds the store for a whole-store operation.
			if errors.Is(err, memory.ErrStoreBusy) {
				writeJSON(w, 503, map[string]any{"error": err.Error(), "code": "busy"})
				return
			}
			// Store-level validation (bad mode/type/rel/polarity …) is caller
			// error, not an internal fault (mirrors Python's ValueError → 400).
			if memory.IsValidationError(err) {
				writeJSON(w, 400, map[string]any{"error": err.Error()})
				return
			}
			if errors.Is(err, memory.ErrNotFound) {
				writeJSON(w, 404, map[string]any{"error": err.Error()})
				return
			}
			writeFailure(w, r, err)
			return
		}
		writePayload(w, status, payload)
	}
}

// callLocked runs a handler while holding storeMu, releasing it (even on panic,
// via defer) before the caller writes the response — the response write must
// not hold the lock. Mirrors Python's `with store_lock: fn(...)`.
func (s *Server) callLocked(fn apiFunc, r *http.Request) (status int, payload any, err error) {
	s.storeMu.Lock()
	defer s.storeMu.Unlock()
	if s.afterCall != nil {
		defer s.afterCall(r.Context())
	}
	// The body/query coercers reject mistyped values by panicking with an
	// *httpError — Go handler signatures give them no error channel of their
	// own. Anything else keeps panicking.
	defer func() {
		if rec := recover(); rec != nil {
			he, ok := rec.(*httpError)
			if !ok {
				panic(rec)
			}
			status, payload, err = 0, nil, he
		}
	}()
	// The scope is the store's while the request runs.
	leave, err := s.enterScope(r)
	if err != nil {
		return 0, nil, err
	}
	defer leave()
	return fn(r)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		body, status = []byte(`{"error":"failed to encode response"}`), 500
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

func (s *Server) health(r *http.Request) (int, any, error) {
	n, err := s.whole.Count(r.Context())
	if err != nil {
		return 0, nil, err
	}
	// Liveness only — the collection name is intentionally omitted so an
	// unauthenticated probe cannot enumerate the store (matches Python).
	return 200, map[string]any{"status": "ok", "count": n}, nil
}

func (s *Server) ready(r *http.Request) (int, any, error) {
	// Readiness (distinct from the always-open liveness /health): exercises the
	// backend and an actual embed so orchestrators learn whether the store can
	// serve requests. 503 when any dependency check fails.
	//
	// Auth-exempt like /health, so the body is deliberately minimal: only the
	// overall flag and a per-check ok bool. Raw error strings, provider
	// latency/dim, and paths are withheld so an unauthenticated probe can't
	// enumerate backend internals — use `houkai doctor` for the detailed
	// report.
	rep := s.readiness(r)
	status := 200
	if b, _ := rep["ready"].(bool); !b {
		status = 503
	}
	safe := map[string]any{"ready": rep["ready"]}
	if checks, ok := rep["checks"].(map[string]any); ok {
		sc := map[string]any{}
		for name, c := range checks {
			okv := false
			if m, ok := c.(map[string]any); ok {
				okv, _ = m["ok"].(bool)
			}
			sc[name] = map[string]any{"ok": okv}
		}
		safe["checks"] = sc
	}
	return status, safe, nil
}

func (s *Server) stats(r *http.Request) (int, any, error) {
	st, err := s.store.Stats(r.Context())
	if err != nil {
		return 0, nil, err
	}
	st["path"] = s.path
	st["collection"] = s.collection
	// Upstream's /stats names the size "count"; "total" is what this port
	// said before, kept for whoever reads it.
	st["count"] = st["total"]
	return 200, st, nil
}

func (s *Server) metrics(r *http.Request) (int, any, error) {
	m, err := s.store.Metrics(r.Context())
	if err != nil {
		return 0, nil, err
	}
	quota, err := s.store.QuotaStatus(r.Context())
	if err != nil {
		return 0, nil, err
	}
	return metricsPayload(r, m, quota)
}

func (s *Server) purgeExpired(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	dry := bodyBool(b, "dry_run")
	purged, err := s.store.PurgeExpired(r.Context(), 0, dry)
	if err != nil {
		return 0, nil, err
	}
	ids := make([]string, len(purged))
	for i, p := range purged {
		ids[i] = p.ID
	}
	return 200, map[string]any{"purged": len(purged), "dry_run": dry, "ids": ids}, nil
}

func journalEntryDict(e memory.JournalEntry) map[string]any {
	return map[string]any{
		"seq": e.Seq, "ts": e.TS, "op": string(e.Op), "actor": e.Actor, "id": e.ID,
		"before": e.Before, "after": e.After, "meta": e.Meta,
		"summary": e.Summary(),
	}
}

func (s *Server) history(r *http.Request) (int, any, error) {
	id := r.PathValue("id")
	entries, err := s.store.History(r.Context(), id, true)
	if err != nil {
		return 0, nil, err
	}
	// Distinguish an unknown id from a live memory with no journal history.
	if len(entries) == 0 {
		if _, gerr := s.store.GetByID(r.Context(), id); errors.Is(gerr, memory.ErrNotFound) {
			return 0, nil, errStatus(404, "memory not found")
		}
	}
	out := make([]map[string]any, len(entries))
	for i, e := range entries {
		out[i] = journalEntryDict(e)
	}
	return 200, map[string]any{"id": id, "history": out}, nil
}

func (s *Server) stateAt(r *http.Request) (int, any, error) {
	raw := qsStr(r, "ts", "")
	if raw == "" {
		return 0, nil, errStatus(400, "missing required field: ts")
	}
	ts, err := parseTimeVal(raw)
	if err != nil {
		return 0, nil, err
	}
	mems, err := s.store.StateAt(r.Context(), ts)
	if err != nil {
		return 0, nil, err
	}
	out := make([]map[string]any, len(mems))
	for i, m := range mems {
		out[i] = memDict(m)
	}
	return 200, map[string]any{"ts": ts, "count": len(mems), "memories": out}, nil
}

func (s *Server) getAt(r *http.Request) (int, any, error) {
	raw := qsStr(r, "ts", "")
	if raw == "" {
		return 0, nil, errStatus(400, "missing required field: ts")
	}
	ts, err := parseTimeVal(raw)
	if err != nil {
		return 0, nil, err
	}
	mem, err := s.store.GetAt(r.Context(), r.PathValue("id"), ts)
	if err != nil {
		return 0, nil, err
	}
	if mem == nil {
		return 0, nil, errStatus(404, "memory did not exist at that time")
	}
	return 200, memDict(*mem), nil
}

func (s *Server) list(r *http.Request) (int, any, error) {
	limit := qsInt(r, "limit", 20)
	inc := qsBool(r, "include_superseded")
	incExp := qsBool(r, "include_expired")
	mems, err := s.store.ListRecent(r.Context(), limit, inc, incExp)
	if err != nil {
		return 0, nil, err
	}
	out := make([]map[string]any, len(mems))
	for i, m := range mems {
		out[i] = memDict(m)
	}
	return 200, map[string]any{"memories": out}, nil
}

func (s *Server) remember(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	text, err := requireStr(b, "text")
	if err != nil {
		return 0, nil, err
	}
	opts := memory.RememberOpts{
		Type:       memory.MemoryType(bodyStr(b, "type", string(memory.Semantic))),
		Tags:       bodyStrSlice(b, "tags"),
		Importance: bodyFloatPtr(b, "importance"), // nil = unset → store default
		Source:     bodyStr(b, "source", ""),
		Polarity:   bodyInt(b, "polarity", 0),
		OnConflict: memory.ConflictPolicy(bodyStr(b, "on_conflict", "")),
		Entities:   strList(b, "entities"),
		Pinned:     bodyBool(b, "pinned"),
		Trust:      memory.TrustLevel(bodyStr(b, "trust", "")),
		Idempotent: bodyBool(b, "idempotent"),
	}
	opts.ValidFrom, opts.ValidUntil = bodyF64Ptr(b, "valid_from"), bodyF64Ptr(b, "valid_until")
	opts.ExpiresAt, opts.TTLSeconds = bodyF64Ptr(b, "expires_at"), bodyF64Ptr(b, "ttl_seconds")
	evicted := s.store.QuotaEvicted()
	mem, stored, conflicts, err := s.store.Remember(r.Context(), text, opts)
	if err != nil {
		var ce *memory.ConflictError
		if errors.As(err, &ce) {
			return 409, conflictPayload(ce.Conflicts), nil
		}
		return 0, nil, err
	}
	if !stored {
		// Two very different reasons to write nothing. A conflict policy
		// rejected the write → 409 with the conflicts. An idempotent repeat
		// found the existing row and bumped it → the feature working, so 200
		// with that row and stored:false. Mapping both onto 409 made every
		// replayed batch fail against a store that already knew the fact.
		if len(conflicts) > 0 {
			return 409, conflictPayload(conflicts), nil
		}
		out := memDict(mem)
		out["stored"] = false
		return 200, out, nil
	}
	s.store.NoteWrite(r.Context(), []string{mem.ID})
	out := memDict(mem)
	out["stored"] = true
	if n := s.store.QuotaEvicted() - evicted; n > 0 {
		out["evicted"] = n // what the write moved out, absent when it was none
	}
	return 201, out, nil
}

func (s *Server) rememberMany(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	rawItems, ok := b["items"].([]any)
	if !ok {
		return 0, nil, errStatus(400, "body must include an 'items' array")
	}
	items := make([]memory.RememberItem, 0, len(rawItems))
	for i, raw := range rawItems {
		it, ok := raw.(map[string]any)
		if !ok {
			return 0, nil, errStatus(400, "items[%d]: must be an object", i)
		}
		text, err := requireStr(it, "text")
		if err != nil {
			return 0, nil, errStatus(400, "items[%d]: missing 'text'", i)
		}
		ri := memory.RememberItem{
			Text: text,
			RememberOpts: memory.RememberOpts{
				Type:       memory.MemoryType(bodyStr(it, "type", string(memory.Semantic))),
				Tags:       bodyStrSlice(it, "tags"),
				Importance: bodyFloatPtr(it, "importance"),
				Source:     bodyStr(it, "source", ""),
				Polarity:   bodyInt(it, "polarity", 0),
				Pinned:     bodyBool(it, "pinned"),
				Trust:      memory.TrustLevel(bodyStr(it, "trust", "")),
				Entities:   strList(it, "entities"),
			},
		}
		ri.ValidFrom, ri.ValidUntil = bodyF64Ptr(it, "valid_from"), bodyF64Ptr(it, "valid_until")
		ri.ExpiresAt, ri.TTLSeconds = bodyF64Ptr(it, "expires_at"), bodyF64Ptr(it, "ttl_seconds")
		items = append(items, ri)
	}
	batchSize := bodyInt(b, "batch_size", 256)
	started := float64(time.Now().UnixNano()) / 1e9
	evicted := s.store.QuotaEvicted()
	mems, err := s.store.RememberMany(
		r.Context(), items, batchSize,
		memory.ConflictPolicy(bodyStr(b, "on_conflict", "")),
		bodyBool(b, "idempotent"),
	)
	if err != nil {
		return 0, nil, err // validation (raise / bad item) → 400 via wrap
	}
	s.store.NoteWritten(r.Context(), mems, started)
	out := make([]map[string]any, len(mems))
	// `stored` is how many rows the batch CREATED. An idempotent replay returns
	// the pre-existing rows, and reporting len(mems) told the client it had
	// written N rows when it had written none. Counting distinct new ids also
	// collapses intra-batch duplicates, which map to one row.
	created := map[string]bool{}
	for i, m := range mems {
		out[i] = memDict(m)
		if m.CreatedAt >= started {
			created[m.ID] = true
		}
	}
	status := 201
	if len(created) == 0 {
		status = 200
	}
	payload := map[string]any{"stored": len(created), "memories": out}
	if n := s.store.QuotaEvicted() - evicted; n > 0 {
		payload["evicted"] = n
	}
	return status, payload, nil
}

func (s *Server) getOne(r *http.Request) (int, any, error) {
	mem, err := s.store.GetByID(r.Context(), r.PathValue("id"))
	if errors.Is(err, memory.ErrNotFound) {
		return 0, nil, errStatus(404, "memory not found")
	}
	if err != nil {
		return 0, nil, err
	}
	_, _ = s.store.NoteUse(r.Context(), []string{mem.ID}, "opened")
	return 200, memDict(mem), nil
}

// edit updates fields of a memory in place (PATCH /memories/{id}).
// Uniform null semantics mirror Python: null / omitted means "leave
// unchanged" for every field except `source`, where an explicit null clears.
// An explicit [] clears tags.
func (s *Server) edit(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	if len(b) == 0 {
		return 0, nil, errStatus(400, "empty edit: provide at least one field")
	}
	var opts memory.EditOpts
	// These four count as editable fields too: `{"pinned": true}` or a
	// validity correction alone is a legitimate edit, and dropping to the
	// "no editable fields" 400 silently made pin/trust/valid-time edits
	// impossible over HTTP.
	fields := 0
	if b["pinned"] != nil {
		v := bodyBool(b, "pinned")
		opts.Pinned = &v
		fields++
	}
	if v := bodyStr(b, "trust", ""); v != "" {
		t := memory.TrustLevel(v)
		opts.Trust = &t
		fields++
	}
	// Valid time: correct the interval during which the memory was true. 0 on
	// an end reopens it.
	if opts.ValidFrom = bodyF64Ptr(b, "valid_from"); opts.ValidFrom != nil {
		fields++
	}
	if opts.ValidUntil = bodyF64Ptr(b, "valid_until"); opts.ValidUntil != nil {
		fields++
	}
	if b["text"] != nil {
		v := optStr(b, "text")
		opts.Text = &v
		fields++
	}
	if b["type"] != nil {
		mt := memory.MemoryType(optStr(b, "type"))
		opts.Type = &mt
		fields++
	}
	if opts.Tags = strList(b, "tags"); opts.Tags != nil {
		fields++
	}
	if p := bodyFloatPtr(b, "importance"); p != nil {
		opts.Importance = p
		fields++
	}
	if raw, present := b["polarity"]; present && raw != nil {
		n := bodyInt(b, "polarity", 0)
		opts.Polarity = &n
		fields++
	}
	if opts.ExpiresAt = bodyF64Ptr(b, "expires_at"); opts.ExpiresAt != nil { // 0 clears the TTL
		fields++
	}
	if _, present := b["source"]; present {
		src := optStr(b, "source") // null → "" (clears)
		opts.Source = &src
		fields++
	}
	if opts.Entities = strList(b, "entities"); opts.Entities != nil {
		fields++
	}
	if fields == 0 {
		return 0, nil, errStatus(400, "no editable fields in body")
	}
	mem, err := s.store.Edit(r.Context(), r.PathValue("id"), opts)
	if err != nil {
		if errors.Is(err, memory.ErrNotFound) {
			return 0, nil, errStatus(404, "memory not found")
		}
		return 0, nil, err // validation → 400 via wrap
	}
	return 200, memDict(mem), nil
}

func (s *Server) forget(r *http.Request) (int, any, error) {
	id := r.PathValue("id")
	_, _ = s.store.NoteUse(r.Context(), []string{id}, "forgotten") // before it goes
	ok, err := s.store.Forget(r.Context(), id)
	if err != nil {
		return 0, nil, err
	}
	if !ok {
		return 0, nil, errStatus(404, "memory not found")
	}
	return 200, map[string]any{"forgotten": true, "id": id}, nil
}

func (s *Server) neighbors(r *http.Request) (int, any, error) {
	id := r.PathValue("id")
	hits, err := s.store.Neighbors(
		r.Context(),
		id,
		qsStr(r, "rel", ""),
		qsStr(r, "direction", "both"),
		qsInt(r, "depth", 1),
	)
	if err != nil {
		return 0, nil, err
	}
	// Distinguish an unknown id from a real memory with no links — the same
	// check /history and /versions make. Without it this was the only
	// /memories/{id}/… route that answered 200 for an id that does not exist,
	// leaving the client unable to tell "no neighbours" from "no memory".
	if len(hits) == 0 {
		if _, gerr := s.store.GetByID(r.Context(), id); errors.Is(gerr, memory.ErrNotFound) {
			return 0, nil, errStatus(404, "memory not found")
		}
	}
	out := make([]map[string]any, len(hits))
	for i, h := range hits {
		d := memDict(h.Memory)
		d["rel"] = h.Rel
		out[i] = d
	}
	return 200, map[string]any{"neighbors": out}, nil
}

func (s *Server) recall(r *http.Request) (int, any, error) {
	query, opts, k, err := s.recallParams(r)
	if err != nil {
		return 0, nil, err
	}
	hits, err := s.store.Recall(r.Context(), query, k, opts)
	if err != nil {
		return 0, nil, err
	}
	s.store.NoteRecalled(r.Context(), query, hits, opts)
	payload := map[string]any{}
	if len(hits) > 0 && hits[0].Explain["_query"] != nil {
		payload["query"] = hits[0].Explain["_query"]
		delete(hits[0].Explain, "_query")
	}
	out := make([]map[string]any, len(hits))
	for i, h := range hits {
		d := memDict(h.Memory)
		d["score"] = round4(h.Score)
		if h.Explain != nil {
			d["explain"] = h.Explain
		}
		if a := h.Around; a != nil {
			d["context_before"], d["context_after"], d["chunk_index"] = a.Before, a.After, a.ChunkIndex
		}
		out[i] = d
	}
	payload["results"] = out
	return 200, payload, nil
}

func (s *Server) recallPack(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	query, err := requireStr(b, "query")
	if err != nil {
		return 0, nil, err
	}
	since, until, err := bodySinceUntil(b)
	if err != nil {
		return 0, nil, err
	}
	packOpts := memory.PackOpts{
		TokenBudget:       bodyInt(b, "token_budget", memory.DefaultTokenBudget),
		Type:              memory.MemoryType(bodyStr(b, "type", "")),
		Tag:               bodyStr(b, "tag", ""),
		MinImportance:     float32(bodyFloat(b, "min_importance", 0)),
		Source:            bodyStr(b, "source", ""),
		Since:             since,
		Until:             until,
		Mode:              memory.RecallMode(bodyStr(b, "mode", string(memory.ModeHybrid))),
		MaxItems:          bodyInt(b, "max_items", 50),
		IncludeSuperseded: bodyBool(b, "include_superseded"),
		Fusion:            memory.FusionMode(bodyStr(b, "fusion", "")),
		Weights:           weightsFromBody(b),
		Diversity:         bodyFloatPtr(b, "diversity"),
		DedupThreshold:    bodyFloatPtr(b, "dedup_threshold"),
		MinCosine:         bodyFloatPtr(b, "min_cosine"),
		Expand:            expandFromBody(b),
		Compress:          bodyBool(b, "compress"),
		CompressThreshold: float32(bodyFloat(b, "compress_threshold", 0.30)),
		CompressMinGroup:  bodyInt(b, "compress_min_group", 2),
		// Same gap as recall had: these were reachable through the MCP tool but
		// not over HTTP, so an HTTP client could not set a trust floor on the
		// one call whose output goes straight into a model's context.
		MinTrust:      memory.TrustLevel(bodyStr(b, "min_trust", "")),
		LexicalIndex:  memory.LexicalIndexMode(bodyStr(b, "lexical_index", "")),
		IncludePinned: bodyBool(b, "include_pinned"),
		AsOf:          bodyFloat(b, "as_of", 0),
		SanitizeQuery: sanitizeBody(b),
		Fence:         bodyBool(b, "fence"),
		Entity:        optStr(b, "entity"),
		Context:       bodyInt(b, "context", 0),
		ExcludeTags:   strList(b, "exclude_tags"),
		NoTouch:       !bodyBoolDef(b, "touch", true),
		Header:        headerArg(b),

		SurfaceConflicts: bodyBool(b, "surface_conflicts"),
	}
	res, err := s.store.RecallPack(r.Context(), query, packOpts)
	if err != nil {
		return 0, nil, err
	}
	s.store.NotePacked(r.Context(), query, res, packOpts)
	return 200, packResponse(res), nil
}

// headerArg: absent is the default heading (nil), an explicit "" none.
func headerArg(b map[string]any) *string {
	if b["header"] == nil {
		return nil
	}
	h := optStr(b, "header")
	return &h
}

// packResponse renders a PackResult as an HTTP JSON payload, including any
// compressed groups.
func packResponse(res memory.PackResult) map[string]any {
	items := make([]map[string]any, len(res.Items))
	for i, p := range res.Items {
		d := memDict(p.Memory)
		d["score"] = round4(p.Score)
		d["tokens"] = p.Tokens
		items[i] = d
	}
	out := map[string]any{
		"text":        res.Text,
		"used_tokens": res.UsedTokens,
		"budget":      res.Budget,
		"truncated":   res.Truncated,
		"items":       items,
	}
	// Only when asked for, so an unfenced response is unchanged.
	if res.Fenced {
		out["fenced"], out["overhead_tokens"] = true, res.OverheadTokens
	}
	if len(res.CompressedGroups) > 0 {
		groups := make([]map[string]any, len(res.CompressedGroups))
		for i, g := range res.CompressedGroups {
			groups[i] = map[string]any{
				"ids": g.IDs(), "count": len(g.Memories), "text": g.Text, "tokens": g.Tokens,
			}
		}
		out["compressed_groups"] = groups
	}
	for k, v := range res.ConflictInfo() {
		out[k] = v
	}
	return out
}

func (s *Server) autoContext(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	task, err := requireStr(b, "task")
	if err != nil {
		return 0, nil, err
	}
	res, err := s.store.AutoContextPack(r.Context(), task, memory.AutoContextOpts{
		TokenBudget:       bodyInt(b, "token_budget", memory.DefaultTokenBudget),
		MaxPhrases:        bodyInt(b, "max_phrases", 3),
		Mode:              memory.RecallMode(bodyStr(b, "mode", string(memory.ModeHybrid))),
		MinCosine:         bodyFloatPtr(b, "min_cosine"),
		Compress:          bodyBool(b, "compress"),
		CompressThreshold: float32(bodyFloat(b, "compress_threshold", 0.30)),
		CompressMinGroup:  bodyInt(b, "compress_min_group", 2),
		LexicalIndex:      memory.LexicalIndexMode(bodyStr(b, "lexical_index", "")),
		MinTrust:          memory.TrustLevel(bodyStr(b, "min_trust", "")),
		NoTouch:           !bodyBoolDef(b, "touch", true),
		SanitizeQuery:     sanitizeBody(b),
		Fence:             bodyBool(b, "fence"),
		Header:            headerArg(b),
		Weights:           weightsFromBody(b),
	})
	if err != nil {
		return 0, nil, err
	}
	s.store.NotePackedTask(r.Context(), task, res, bodyBoolDef(b, "touch", true))
	out := packResponse(res)
	out["queries"] = res.Queries
	return 200, out, nil
}

func (s *Server) link(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	src, err := requireStr(b, "src_id")
	if err != nil {
		return 0, nil, err
	}
	dst, err := requireStr(b, "dst_id")
	if err != nil {
		return 0, nil, err
	}
	if err := s.store.Link(r.Context(), src, dst, bodyStr(b, "rel", memory.RelRelated)); err != nil {
		if errors.Is(err, memory.ErrNotFound) {
			return 0, nil, errStatus(404, "%s", err.Error())
		}
		return 0, nil, err // validation → 400 via wrap
	}
	_, _ = s.store.NoteUse(r.Context(), []string{src, dst}, "linked")
	return 200, map[string]any{"ok": true}, nil
}

func (s *Server) unlink(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	src, err := requireStr(b, "src_id")
	if err != nil {
		return 0, nil, err
	}
	dst, err := requireStr(b, "dst_id")
	if err != nil {
		return 0, nil, err
	}
	removed, err := s.store.Unlink(r.Context(), src, dst, bodyStr(b, "rel", ""))
	if err != nil {
		return 0, nil, err
	}
	return 200, map[string]any{"removed": removed}, nil
}

func (s *Server) supersede(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	oldID, err := requireStr(b, "old_id")
	if err != nil {
		return 0, nil, err
	}
	newID, err := requireStr(b, "new_id")
	if err != nil {
		return 0, nil, err
	}
	if err := s.store.Supersede(r.Context(), oldID, newID); err != nil {
		if errors.Is(err, memory.ErrNotFound) {
			return 0, nil, errStatus(404, "%s", err.Error())
		}
		return 0, nil, err // validation (self/cycle) → 400 via wrap
	}
	_, _ = s.store.NoteUse(r.Context(), []string{oldID}, "superseded")
	return 200, map[string]any{"ok": true}, nil
}

func (s *Server) conflicts(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	found, err := s.store.FindConflicts(r.Context(),
		bodyStr(b, "memory_id", ""), float32(bodyFloat(b, "threshold", 0)))
	if err != nil {
		return 0, nil, err
	}
	out := make([]map[string]any, len(found))
	for i, c := range found {
		out[i] = map[string]any{
			"kind": string(c.Kind), "reason": c.Reason, "similarity": c.Similarity,
			"a": map[string]any{"id": c.A.ID, "text": clip(c.A.Text, 120), "type": string(c.A.Type)},
			"b": map[string]any{"id": c.B.ID, "text": clip(c.B.Text, 120), "type": string(c.B.Type)},
		}
	}
	return 200, map[string]any{"conflicts": out}, nil
}

func (s *Server) restore(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	id, err := requireStr(b, "memory_id")
	if err != nil {
		return 0, nil, err
	}
	if _, err := s.store.GetByID(r.Context(), id); err != nil {
		return 0, nil, errStatus(404, "memory not found")
	}
	ok, err := s.store.Restore(r.Context(), id)
	if err != nil {
		return 0, nil, err
	}
	return 200, map[string]any{"restored": ok, "id": id}, nil
}

func (s *Server) subgraph(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	ids := bodyStrSlice(b, "memory_ids")
	if len(ids) == 0 {
		return 0, nil, errStatus(400, "missing required field: memory_ids")
	}
	graph, err := s.store.Subgraph(r.Context(), ids, bodyInt(b, "depth", 1))
	if err != nil {
		return 0, nil, err
	}
	nodes := make([]map[string]any, len(graph.Nodes))
	for i, n := range graph.Nodes {
		nodes[i] = memDict(n)
	}
	edges := make([]map[string]any, len(graph.Edges))
	for i, e := range graph.Edges {
		edges[i] = map[string]any{"src": e.From, "dst": e.To, "rel": e.Rel}
	}
	return 200, map[string]any{"nodes": nodes, "edges": edges}, nil
}

// undo reverses a journaled mutation: the newest, one by number or exact ts,
// or the newest touching a given memory.
func (s *Server) undo(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	j := s.store.Journal()
	if j == nil {
		return 0, nil, errStatus(409, "journaling is disabled — nothing to undo")
	}
	var entry *memory.JournalEntry
	if seq, given := bodySeq(b); given {
		if entry = j.FindBySeq(seq); entry == nil {
			return 0, nil, errStatus(404, "no journal entry with seq=%d", seq)
		}
	} else if p := bodyFloatPtr(b, "ts"); p != nil {
		ts := bodyFloat(b, "ts", 0)
		found, ferr := j.FindByTS(ts, 1e-3)
		if ferr != nil || found == nil {
			return 0, nil, errStatus(404, "no journal entry at ts=%v", ts)
		}
		entry = found
	} else {
		if entry, err = s.store.LatestEntry(r.Context(), bodyStr(b, "memory_id", "")); err != nil {
			return 0, nil, err
		}
		if entry == nil {
			return 0, nil, errStatus(404, "no journal entry to undo")
		}
	}
	ok, err := s.store.Undo(r.Context(), *entry)
	if err != nil {
		return 0, nil, err
	}
	return 200, map[string]any{"ok": ok, "op": string(entry.Op), "id": entry.ID,
		"ts": entry.TS, "seq": entry.Seq, "actor": entry.Actor}, nil
}

// nuke deletes every memory, guarded by an explicit confirm string so a stray
// request can't empty the store.
func (s *Server) nuke(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	if bodyStr(b, "confirm", "") != "DELETE ALL" {
		return 0, nil, errStatus(400, `refusing to nuke: pass {"confirm": "DELETE ALL"}`)
	}
	n, err := s.store.Nuke(r.Context())
	if err != nil {
		return 0, nil, err
	}
	return 200, map[string]any{"ok": true, "deleted": n}, nil
}

func (s *Server) journalTail(r *http.Request) (int, any, error) {
	j := s.store.Journal()
	if j == nil {
		return 200, map[string]any{"count": 0, "entries": []any{}}, nil
	}
	since, _, err := timeparse.Parse(r.URL.Query().Get("since"))
	if err != nil {
		return 0, nil, errStatus(400, "%s", err.Error())
	}
	entries, err := j.Read(memory.ReadOpts{
		Op:    r.URL.Query().Get("op"),
		Since: since,
	})
	if err != nil {
		return 0, nil, err
	}
	if n := qsInt(r, "n", 20); n > 0 && len(entries) > n {
		entries = entries[len(entries)-n:]
	}
	out := make([]map[string]any, len(entries))
	for i, e := range entries {
		out[i] = journalEntryDict(e)
	}
	return 200, map[string]any{"count": len(out), "entries": out}, nil
}

// archiveRouteAllowed gates /export and /import: they reach past the store
// onto the server's filesystem (arbitrary read into the store / arbitrary .gz
// write), so unlike the store-scoped routes they require a configured token
// outright. A peer-address check is no substitute: the handler accepts any
// Content-Type, so even a loopback bind is reachable by a drive-by
// cross-origin POST from a browser, and localhost proxies forward remote
// callers with a loopback peer address. Local tokenless workflows use the
// CLI (`houkai export` / `houkai import`), which talks to the store directly.
func (s *Server) archiveRouteAllowed(_ *http.Request) error {
	if s.token != "" {
		return nil
	}
	return errStatus(403, "archive routes read/write server-side paths and "+
		"require a configured auth token; use the `houkai export` / "+
		"`houkai import` CLI commands for tokenless local use")
}

// export writes a .ahkai archive to a server-side path. The path is resolved
// on the server; this route requires a configured auth token (see
// archiveRouteAllowed).
func (s *Server) export(r *http.Request) (int, any, error) {
	if err := s.archiveRouteAllowed(r); err != nil {
		return 0, nil, err
	}
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	path, err := diskPath(b)
	if err != nil {
		return 0, nil, err
	}
	since, err := parseTimeVal(b["since"])
	if err != nil {
		return 0, nil, err
	}
	var types []memory.MemoryType
	for _, t := range bodyStrSlice(b, "types") {
		types = append(types, memory.MemoryType(t))
	}
	summary, err := s.store.Export(r.Context(), path, memory.ExportOpts{
		IncludeVectors:    bodyBoolDef(b, "include_vectors", true),
		IncludeSuperseded: bodyBool(b, "include_superseded"),
		Types:             types,
		Tags:              bodyStrSlice(b, "tags"),
		Since:             since,
	})
	if err != nil {
		return 0, nil, diskError("export", path, err)
	}
	return 200, summary, nil
}

func (s *Server) importArchive(r *http.Request) (int, any, error) {
	if err := s.archiveRouteAllowed(r); err != nil {
		return 0, nil, err
	}
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	path, err := diskPath(b)
	if err != nil {
		return 0, nil, err
	}
	summary, err := s.store.Import(r.Context(), path, memory.ImportOpts{
		OnConflict:        memory.ImportConflictPolicy(bodyStr(b, "on_conflict", "")),
		RegenerateVectors: bodyBool(b, "regenerate_vectors"),
		DryRun:            bodyBool(b, "dry_run"),
		Evict:             bodyBool(b, "evict"),
	})
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return 0, nil, errStatus(404, "archive not found: %s", path)
		}
		// Mirror Python's status mapping: id collisions are a conflict (409),
		// any other import failure (bad format, model mismatch) is caller
		// error (400) — neither is an internal fault.
		var conflict *memory.ImportConflictError
		if errors.As(err, &conflict) {
			return 0, nil, errStatus(409, "%s", err.Error())
		}
		if errors.As(err, new(syscall.Errno)) {
			return 0, nil, diskError("import", path, err)
		}
		return 0, nil, errStatus(400, "%s", err.Error())
	}
	return 200, summary, nil
}

// recallParams pulls recall arguments from a JSON body (POST) or query (GET).
func (s *Server) recallParams(r *http.Request) (string, memory.RecallOpts, int, error) {
	if r.Method == http.MethodPost {
		b, err := readBody(r)
		if err != nil {
			return "", memory.RecallOpts{}, 0, err
		}
		query, err := requireStr(b, "query")
		if err != nil {
			return "", memory.RecallOpts{}, 0, err
		}
		since, until, err := bodySinceUntil(b)
		if err != nil {
			return "", memory.RecallOpts{}, 0, err
		}
		return query, memory.RecallOpts{
			Type:              memory.MemoryType(bodyStr(b, "type", "")),
			Tag:               bodyStr(b, "tag", ""),
			MinImportance:     float32(bodyFloat(b, "min_importance", 0)),
			Source:            bodyStr(b, "source", ""),
			Since:             since,
			Until:             until,
			Mode:              memory.RecallMode(bodyStr(b, "mode", string(memory.ModeSemantic))),
			Overfetch:         bodyInt(b, "overfetch", 4),
			IncludeSuperseded: bodyBool(b, "include_superseded"),
			IncludeExpired:    bodyBool(b, "include_expired"),
			Fusion:            memory.FusionMode(bodyStr(b, "fusion", "")),
			Weights:           weightsFromBody(b),
			Diversity:         bodyFloatPtr(b, "diversity"),
			DedupThreshold:    bodyFloatPtr(b, "dedup_threshold"),
			MinCosine:         bodyFloatPtr(b, "min_cosine"),
			Expand:            expandFromBody(b),
			NoTouch:           !bodyBoolDef(b, "touch", true),
			Explain:           bodyBool(b, "explain"),
			// These three were reachable through the MCP tool and through the
			// Python port's HTTP recall, but not here — so an HTTP client of the
			// Go server had no trust floor at all.
			MinTrust:     memory.TrustLevel(bodyStr(b, "min_trust", "")),
			LexicalIndex: memory.LexicalIndexMode(bodyStr(b, "lexical_index", "")),
			AsOf:         bodyFloat(b, "as_of", 0),

			SanitizeQuery: sanitizeBody(b),
			Entity:        optStr(b, "entity"),
			Context:       bodyInt(b, "context", 0),
			ExcludeTags:   strList(b, "exclude_tags"),
		}, bodyInt(b, "k", 5), nil
	}

	query := qsStr(r, "query", "")
	if query == "" {
		return "", memory.RecallOpts{}, 0, errStatus(400, "missing required field: query")
	}
	since, until, err := qsSinceUntil(r)
	if err != nil {
		return "", memory.RecallOpts{}, 0, err
	}
	return query, memory.RecallOpts{
		Type:              memory.MemoryType(qsStr(r, "type", "")),
		Tag:               qsStr(r, "tag", ""),
		MinImportance:     float32(qsFloat(r, "min_importance", 0)),
		Source:            qsStr(r, "source", ""),
		Since:             since,
		Until:             until,
		Mode:              memory.RecallMode(qsStr(r, "mode", string(memory.ModeSemantic))),
		Overfetch:         qsInt(r, "overfetch", 4),
		IncludeSuperseded: qsBool(r, "include_superseded"),
		IncludeExpired:    qsBool(r, "include_expired"),
		Explain:           qsBool(r, "explain"),
		// Plain scalars, so they map onto a query string too. touch=false
		// lets eval/monitoring traffic recall without inflating access
		// counters, which feed decay reinforcement.
		NoTouch:      !qsBoolDef(r, "touch", true),
		MinTrust:     memory.TrustLevel(qsStr(r, "min_trust", "")),
		LexicalIndex: memory.LexicalIndexMode(qsStr(r, "lexical_index", "")),
		AsOf:         qsFloat(r, "as_of", 0),

		SanitizeQuery: qsBoolDef(r, "sanitize_query", sanitize.RemoteDefault()),
		Entity:        qsStr(r, "entity", ""),
		Context:       qsInt(r, "context", 0),
		ExcludeTags:   strings.FieldsFunc(qsStr(r, "exclude_tags", ""), func(c rune) bool { return c == ',' }),
	}, qsInt(r, "k", 5), nil
}

// weightsFromBody builds HybridWeights from the body's `graph`, `entity_weight`
// and `utility_weight`.
// It starts from DefaultWeights so exposing only these add-ons doesn't zero the
// core weights (which Recall would reject). Absent → zero value,
// which Recall replaces with DefaultWeights.
func weightsFromBody(b map[string]any) memory.HybridWeights {
	graph, entity := bodyFloatPtr(b, "graph"), bodyFloatPtr(b, "entity_weight")
	utility := bodyFloatPtr(b, "utility_weight")
	if graph == nil && entity == nil && utility == nil {
		return memory.HybridWeights{}
	}
	w := memory.DefaultWeights()
	if graph != nil {
		w.Graph = *graph
	}
	if entity != nil {
		w.Entity = *entity
	}
	if utility != nil {
		w.Utility = *utility
	}
	return w
}

// expandFromBody builds an *ExpandSpec from a body `expand` object (nil for no
// expansion). Unspecified fields fall back to the same defaults as Python's
// ExpandSpec so the two ports behave identically.
func expandFromBody(b map[string]any) *memory.ExpandSpec {
	if b["expand"] == nil {
		return nil
	}
	raw, ok := b["expand"].(map[string]any)
	if !ok {
		panic(errStatus(400, "expand: must be an object"))
	}
	rels := strList(raw, "rels")
	if len(rels) == 0 {
		rels = []string{"refines", "example_of"}
	}
	return &memory.ExpandSpec{
		Rels: rels, Depth: bodyInt(raw, "depth", 1), Cap: bodyInt(raw, "cap", 5),
		Score: float32(bodyFloat(raw, "score", 0.70)), Decay: float32(bodyFloat(raw, "decay", 1)),
		Rerank: bodyBool(raw, "rerank"), ScoreBy: optStr(raw, "score_by"),
	}
}

func memDict(m memory.Memory) map[string]any {
	links := make([]map[string]any, len(m.Links))
	for i, l := range m.Links {
		links[i] = map[string]any{"to": l.To, "rel": l.Rel}
	}
	// Match Python's _mem_dict, which emits None (JSON null) for these when
	// empty rather than "" / 0.
	var superseded any
	if m.SupersededBy != "" {
		superseded = m.SupersededBy
	}
	var supersededAt any
	if m.SupersededAt != 0 {
		supersededAt = m.SupersededAt
	}
	var source any
	if m.Source != "" {
		source = m.Source
	}
	var expiresAt any
	if m.ExpiresAt != 0 {
		expiresAt = m.ExpiresAt
	}
	out := map[string]any{
		"id":            m.ID,
		"text":          m.Text,
		"type":          string(m.Type),
		"tags":          m.Tags,
		"importance":    m.Importance,
		"source":        source,
		"created_at":    m.CreatedAt,
		"last_accessed": m.LastAccessed,
		"access_count":  m.AccessCount,
		"utility":       math.Round(m.Utility()*1e4) / 1e4,
		"polarity":      m.Polarity,
		"links":         links,
		"superseded_by": superseded,
		"superseded_at": supersededAt,
		"expires_at":    expiresAt,
		// Always present, never elided to null: a REST client can set these on
		// a write, so it has to be able to read them back — and "absent" would
		// be indistinguishable from "not pinned" / "unlabelled".
		"pinned": m.Pinned,
		"trust":  string(memory.TrustOrDefault(m.Trust)),
		// Valid time — when the memory was true, as opposed to when we learned
		// it. 0 on either end means unbounded.
		"valid_from":  m.ValidFrom,
		"valid_until": m.ValidUntil,
		"entities":    m.Entities,
	}
	// Whose it is; the levels that are set, so an unscoped memory reads as
	// it always did.
	for k, v := range m.Scope().AsMap() {
		out[k] = v
	}
	return out
}

func conflictPayload(cs []memory.Conflict) map[string]any {
	out := make([]map[string]any, len(cs))
	for i, c := range cs {
		out[i] = map[string]any{
			"kind": string(c.Kind), "similarity": c.Similarity,
			"other_id": c.B.ID, "other_text": clip(c.B.Text, 100),
		}
	}
	return map[string]any{"stored": false, "conflicts": out}
}

func round4(f float32) float64 {
	// math.Round, not int64(x+0.5) truncation — the latter rounds negative
	// scores (e.g. a min_cosine explain value) toward zero instead of to the
	// nearest step.
	return math.Round(float64(f)*1e4) / 1e4
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// bufferBody reads the request body (bounded by maxBody+1, so readBody can
// still detect an oversized one) into memory and replaces r.Body with it. A
// read error is replayed to readBody, which reports it as before.
func bufferBody(r *http.Request) {
	if r.Body == nil || r.Body == http.NoBody || r.ContentLength > maxBody {
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	_ = r.Body.Close()
	if err != nil {
		r.Body = io.NopCloser(errReader{err})
		return
	}
	r.Body = io.NopCloser(bytes.NewReader(raw))
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func readBody(r *http.Request) (map[string]any, error) {
	if r.ContentLength > maxBody {
		return nil, errStatus(413, "request body too large")
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	if err != nil {
		return nil, errStatus(400, "failed to read body")
	}
	if int64(len(raw)) > maxBody {
		return nil, errStatus(413, "request body too large")
	}
	if len(raw) == 0 {
		return map[string]any{}, nil
	}
	var data any
	if err := json.Unmarshal(raw, &data); err != nil {
		return nil, errStatus(400, "invalid JSON body: %v", err)
	}
	obj, ok := data.(map[string]any)
	if !ok {
		return nil, errStatus(400, "JSON body must be an object")
	}
	if err := brokenText(raw); err != nil {
		return nil, err
	}
	return obj, nil
}

func requireStr(b map[string]any, key string) (string, error) {
	v, ok := b[key]
	if !ok || v == nil {
		return "", errStatus(400, "missing required field: %s", key)
	}
	s, ok := v.(string)
	if !ok || s == "" {
		return "", errStatus(400, "missing required field: %s", key)
	}
	return s, nil
}

// The body coercers below reject mistyped present values by panicking with
// an *httpError, recovered in callLocked into a 400 (mirrors Python's
// coercers raising HttpError). Silent defaulting was destructive in the
// worst case: `{"dry_run": "true"}` coerced to false and ran a real purge.

func bodyStr(b map[string]any, key, def string) string {
	if v := optStr(b, key); v != "" {
		return v
	}
	return def
}

// parseFinite is strconv.ParseFloat without NaN and the infinities, which it
// accepts by name: they compare as nothing and cannot be encoded as JSON.
func parseFinite(s string) (float64, bool) {
	f, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	return f, err == nil && !math.IsNaN(f) && !math.IsInf(f, 0)
}

// bodyF64Ptr reads an optional number in full precision (nil = absent).
func bodyF64Ptr(b map[string]any, key string) *float64 {
	if b[key] == nil {
		return nil
	}
	f := bodyFloat(b, key, 0)
	return &f
}

func bodyFloat(b map[string]any, key string, def float64) float64 {
	switch v := b[key].(type) {
	case nil:
		return def
	case bool:
		// bool would coerce to 0/1 — reject explicitly, like Python.
	case float64:
		return v
	case json.Number:
		f, _ := v.Float64()
		return f
	case string:
		if f, ok := parseFinite(v); ok {
			return f
		}
	}
	panic(errStatus(400, "%s: not a valid number", key))
}

// bodyInt reads an optional integer field, mirroring Python's _body_int.
//
// JSON has one number type, so an integer parameter arrives as a float64 and
// the obvious int(bodyFloat(...)) TRUNCATES: `{"k": 2.7}` silently became
// k=2, hiding the caller's bug, where the Python port answered 400. A value
// that is not a whole number is a client error, not a rounding opportunity.
func bodyInt(b map[string]any, key string, def int) int {
	var f float64
	switch v := b[key].(type) {
	case nil:
		return def
	case bool:
		// bool would coerce to 0/1 — reject explicitly, like Python.
		panic(errStatus(400, "%s: not a valid integer", key))
	case float64:
		f = v
	case json.Number:
		f, _ = v.Float64()
	case string:
		n, err := atoi(v)
		if err != nil {
			panic(errStatus(400, "%s: not a valid integer", key))
		}
		return n
	default:
		panic(errStatus(400, "%s: not a valid integer", key))
	}
	if f != math.Trunc(f) {
		panic(errStatus(400, "%s: not a valid integer", key))
	}
	return wholeNumber(f)
}

// parseBool reads a boolean written as text. Anything unknown is an error, not
// false: for dry_run, false is the dangerous answer.
func parseBool(s string) (value, ok bool) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off", "":
		return false, true
	}
	return false, false
}

func bodyBool(b map[string]any, key string) bool {
	return bodyBoolDef(b, key, false)
}

// bodyBoolDef reads an optional bool defaulting to def when the key is absent.
func bodyBoolDef(b map[string]any, key string, def bool) bool {
	switch v := b[key].(type) {
	case nil:
		return def
	case bool:
		return v
	case string:
		// JSON string "false" must not be truthy (mirrors Python).
		if parsed, ok := parseBool(v); ok {
			return parsed
		}
	case float64:
		if v == 0 || v == 1 {
			return v == 1
		}
	}
	panic(errStatus(400, "%s: not a valid boolean", key))
}

// bodyFloatPtr returns a *float32 for an optional numeric field (nil = absent).
func bodyFloatPtr(b map[string]any, key string) *float32 {
	f := bodyF64Ptr(b, key)
	if f == nil {
		return nil
	}
	x := float32(*f)
	return &x
}

// bodyStrSlice coerces a string-list field. A lone string becomes a
// one-element list — passing it through raw would drop the value entirely.
// Anything other than a string / list of strings is a 400 (mirrors Python's
// _body_tags).
func bodyStrSlice(b map[string]any, key string) []string {
	switch v := b[key].(type) {
	case nil:
		return nil
	case string:
		return []string{v}
	case []any:
		out := make([]string, 0, len(v))
		for _, x := range v {
			s, ok := x.(string)
			if !ok {
				panic(errStatus(400, "%s: must be a string or a list of strings", key))
			}
			out = append(out, s)
		}
		return out
	}
	panic(errStatus(400, "%s: must be a string or a list of strings", key))
}

// bodySinceUntil resolves the since/until time filters from a JSON body. They
// may arrive as numbers (epoch) or strings (ISO / relative span like "7d").
func bodySinceUntil(b map[string]any) (since, until float64, err error) {
	if since, err = parseTimeVal(b["since"]); err != nil {
		return 0, 0, err
	}
	if until, err = parseTimeVal(b["until"]); err != nil {
		return 0, 0, err
	}
	return since, until, nil
}

func parseTimeVal(v any) (float64, error) {
	switch x := v.(type) {
	case nil:
		return 0, nil
	case float64:
		return x, nil
	case json.Number:
		f, _ := x.Float64()
		return f, nil
	case string:
		ts, _, perr := timeparse.Parse(x)
		if perr != nil {
			return 0, errStatus(400, "%s", perr.Error())
		}
		return ts, nil
	}
	return 0, errStatus(400, "invalid time value: %v", v)
}

func qsStr(r *http.Request, key, def string) string {
	if v := r.URL.Query().Get(key); v != "" {
		return v
	}
	return def
}

func qsInt(r *http.Request, key string, def int) int {
	v := r.URL.Query().Get(key)
	if v == "" {
		return def
	}
	n, err := atoi(v)
	if err != nil {
		panic(errStatus(400, "'%s' is not a valid integer", v))
	}
	return n
}

func qsFloat(r *http.Request, key string, def float64) float64 {
	v := r.URL.Query().Get(key)
	if v == "" {
		return def
	}
	f, ok := parseFinite(v)
	if !ok {
		panic(errStatus(400, "'%s' is not a valid number", v))
	}
	return f
}

func qsBool(r *http.Request, key string) bool {
	return qsBoolDef(r, key, false)
}

func qsBoolDef(r *http.Request, key string, def bool) bool {
	v := r.URL.Query().Get(key)
	if v == "" {
		return def
	}
	parsed, ok := parseBool(v)
	if !ok {
		panic(errStatus(400, "'%s' is not a valid boolean", v))
	}
	return parsed
}

func qsSinceUntil(r *http.Request) (since, until float64, err error) {
	if since, _, err = timeparse.Parse(r.URL.Query().Get("since")); err != nil {
		return 0, 0, errStatus(400, "%s", err.Error())
	}
	if until, _, err = timeparse.Parse(r.URL.Query().Get("until")); err != nil {
		return 0, 0, errStatus(400, "%s", err.Error())
	}
	return since, until, nil
}
