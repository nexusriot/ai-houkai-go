package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/nexusriot/ai-houkai-go/internal/capabilities"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

// Telling a subscribed client that a resource changed.
//
// The change feed (the journal, read by number) says what happened to the
// store, whoever did it: this server, the CLI, the HTTP server, a hook
// draining its queue. A watcher follows it while somebody is subscribed and
// turns each change into the addresses it touches; a client that asked about
// one of them is told to read it again. Nothing is said about what changed,
// and nothing is replayed: a client that was away reads again when it comes
// back.

// NotifyIntervalEnv names the seconds between looks at the change feed.
const NotifyIntervalEnv = "AI_HOUKAI_NOTIFY_INTERVAL"

const (
	defaultNotifyInterval = time.Second
	minNotifyInterval     = 50 * time.Millisecond
)

// Bounds of one look and of what is kept; variables so a test can shrink them.
var (
	notifyPage     = 500
	notifyMaxPages = 20   // per look; a larger backlog is told as "everything changed"
	notifyMaxURIs  = 1024 // addresses somebody is subscribed to
)

// NotifyIntervalFromEnv is the time between looks at the change feed; 0
// switches notifications off.
func NotifyIntervalFromEnv() (time.Duration, error) {
	raw := strings.TrimSpace(os.Getenv(NotifyIntervalEnv))
	if raw == "" {
		return defaultNotifyInterval, nil
	}
	seconds, err := strconv.ParseFloat(raw, 64)
	if err != nil {
		return 0, fmt.Errorf("%s must be a number of seconds, got %q", NotifyIntervalEnv, raw)
	}
	if math.IsNaN(seconds) || seconds < 0 {
		return 0, fmt.Errorf("%s must not be negative", NotifyIntervalEnv)
	}
	if seconds == 0 {
		return 0, nil
	}
	if seconds > float64(math.MaxInt64/int64(time.Second)) {
		return time.Duration(math.MaxInt64), nil
	}
	return max(minNotifyInterval, time.Duration(seconds*float64(time.Second))), nil
}

// WithNotifyInterval sets the time between looks at the change feed while a
// client is subscribed to a resource, instead of reading it from the
// environment; 0 switches the notifications off.
func WithNotifyInterval(d time.Duration) Option {
	return func(o *options) { o.notifyInterval = &d }
}

// notifierInto hands out the server's notifier, for whoever has to stop it.
func notifierInto(dst **notifier) Option {
	return func(o *options) { o.notifierInto = dst }
}

// changeWatcher follows one store's change feed from where it stood when
// first asked.
type changeWatcher struct {
	cursor   int64
	placed   bool
	followed string // the journal the cursor counts in
}

// forget makes the next look start from the present.
func (w *changeWatcher) forget() { w.placed = false }

func journalOf(store *memory.MemoryStore) (path string, head int64) {
	if j := store.Journal(); j != nil {
		return j.Path + "\x00" + j.Scope, j.Head()
	}
	return "", 0
}

// look lists, sorted, the resources changed since the last look; none on the
// first.
func (w *changeWatcher) look(store *memory.MemoryStore) ([]string, error) {
	followed, head := journalOf(store)
	if followed != w.followed {
		// Another store: a number from the last one means nothing here.
		w.followed, w.placed = followed, false
	}
	if !w.placed {
		w.cursor, w.placed = head, true
		return nil, nil
	}
	found := map[string]bool{}
	everything := func() {
		for _, uri := range fixedResources {
			found[uri] = true
		}
	}
	done := false
	for range notifyMaxPages {
		page, err := store.Changes(w.cursor, notifyPage, "full")
		if err != nil {
			return nil, err
		}
		if page.Reset {
			everything()
		}
		for _, c := range page.Changes {
			for _, uri := range urisFor(c) {
				found[uri] = true
			}
		}
		moved := page.Next != w.cursor
		w.cursor = page.Next
		if page.Next >= page.Head || !moved {
			done = true
			break
		}
	}
	if !done {
		_, w.cursor = journalOf(store)
		everything()
	}
	out := make([]string, 0, len(found))
	for uri := range found {
		out = append(out, uri)
	}
	slices.Sort(out)
	return out, nil
}

// watch is one run of the watcher: from the first subscriber to the last.
type watch struct{ stop chan struct{} }

func (w *watch) stopped() bool {
	select {
	case <-w.stop:
		return true
	default:
		return false
	}
}

// notifier tells the sessions subscribed to a resource that it changed.
//
// The feed is read only while somebody is subscribed, by one goroutine that
// starts with the first subscription and ends with the last, so a server
// nobody subscribed to costs nothing and leaves nothing running.
type notifier struct {
	store    *memory.MemoryStore
	o        *options
	interval time.Duration
	send     func(sessionID, uri string) error

	mu      sync.Mutex
	subs    map[string]map[string]bool // address -> ids of the sessions that asked
	current *watch
	closed  bool
	running sync.WaitGroup
	looks   atomic.Int64 // times the feed was looked at
}

func init() { registerSurface(addNotifications) }

func addNotifications(s *server.MCPServer, store *memory.MemoryStore, o *options) {
	// The lists of tools, resources and prompts do not change while a server
	// runs, so list_changed is never promised.
	server.WithResourceCapabilities(true, false)(s)

	n := &notifier{store: store, o: o, subs: map[string]map[string]bool{}}
	if o.notifyInterval != nil {
		n.interval = *o.notifyInterval
	} else if interval, err := NotifyIntervalFromEnv(); err != nil {
		// Serve refuses to start on this; a server built some other way has
		// nobody to tell but the log.
		log.Printf("ai-houkai: %v; resource notifications are off", err)
	} else {
		n.interval = interval
	}
	if n.interval > 0 {
		n.interval = max(minNotifyInterval, n.interval)
	}
	n.send = func(sessionID, uri string) error {
		return s.SendNotificationToSpecificClient(sessionID,
			mcp.MethodNotificationResourceUpdated, map[string]any{"uri": uri})
	}
	if o.notifierInto != nil {
		*o.notifierInto = n
	}

	o.hooks.AddAfterSubscribe(func(ctx context.Context, _ any, req *mcp.SubscribeRequest, _ *mcp.EmptyResult) {
		if session := server.ClientSessionFromContext(ctx); session != nil {
			n.subscribe(session.SessionID(), req.Params.URI)
		}
	})
	o.hooks.AddAfterUnsubscribe(func(ctx context.Context, _ any, req *mcp.UnsubscribeRequest, _ *mcp.EmptyResult) {
		if session := server.ClientSessionFromContext(ctx); session != nil {
			n.unsubscribe(session.SessionID(), req.Params.URI)
		}
	})
	// Told when the client goes, so it is not watched for after.
	o.hooks.AddOnUnregisterSession(func(_ context.Context, session server.ClientSession) {
		n.left(session.SessionID())
	})
}

// subscribe keeps that a session wants to hear of an address. Any address is
// taken, as the protocol asks; whether the mode offers the resource is looked
// at when there is something to tell.
func (n *notifier) subscribe(sessionID, uri string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.closed || n.interval <= 0 {
		return
	}
	sessions, known := n.subs[uri]
	if !known {
		if len(n.subs) >= notifyMaxURIs {
			return
		}
		sessions = map[string]bool{}
		n.subs[uri] = sessions
	}
	sessions[sessionID] = true
	if n.current == nil {
		// Nobody was listening: the watcher starts again, from the present.
		// What was written while nobody listened is not told.
		n.current = &watch{stop: make(chan struct{})}
		n.running.Add(1)
		go n.run(n.current)
	}
}

func (n *notifier) unsubscribe(sessionID, uri string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.drop(sessionID, uri)
	n.rest()
}

// left forgets a session that went away.
func (n *notifier) left(sessionID string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	for uri := range n.subs {
		n.drop(sessionID, uri)
	}
	n.rest()
}

func (n *notifier) drop(sessionID, uri string) {
	if sessions := n.subs[uri]; sessions != nil {
		delete(sessions, sessionID)
		if len(sessions) == 0 {
			delete(n.subs, uri)
		}
	}
}

// rest stops the watcher when the last subscription is gone.
func (n *notifier) rest() {
	if len(n.subs) == 0 && n.current != nil {
		close(n.current.stop)
		n.current = nil
	}
}

// wanted says whether any client is waiting to hear of a change.
func (n *notifier) wanted() bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.subs) > 0
}

// Close forgets every subscription and waits for the watcher to end. The
// store can be closed after it returns.
func (n *notifier) Close() {
	if n == nil {
		return
	}
	n.mu.Lock()
	n.closed = true
	clear(n.subs)
	n.rest()
	n.mu.Unlock()
	n.running.Wait()
}

func (n *notifier) run(w *watch) {
	defer n.running.Done()
	var feed changeWatcher
	// The first look only takes the feed's place: done at once, so that what
	// is written right after subscribing is told.
	n.once(w, &feed)
	ticker := time.NewTicker(n.interval)
	defer ticker.Stop()
	for {
		select {
		case <-w.stop:
			return
		case <-ticker.C:
			n.once(w, &feed)
		}
	}
}

// once looks at the feed and tells whoever listens.
func (n *notifier) once(w *watch, feed *changeWatcher) {
	uris, err := n.look(w, feed)
	if err != nil {
		// The store may be busy, moved or locked: try again later.
		log.Printf("ai-houkai: could not read the change feed: %v", err)
		feed.forget()
		return
	}
	n.publish(w, uris)
}

// look reads the feed under the store lock, as a tool call would.
func (n *notifier) look(w *watch, feed *changeWatcher) ([]string, error) {
	n.o.lock.Lock()
	defer n.o.lock.Unlock()
	if w.stopped() {
		return nil, nil
	}
	defer n.looks.Add(1)
	return feed.look(n.store)
}

// publish tells the subscribed sessions of each address. The store lock is
// not held: a client may read the resource as soon as it is told.
func (n *notifier) publish(w *watch, uris []string) {
	for _, uri := range uris {
		n.mu.Lock()
		if n.current != w {
			// Whoever was listening left during the look; what it found
			// happened before anybody who came since arrived.
			n.mu.Unlock()
			return
		}
		sessions := make([]string, 0, len(n.subs[uri]))
		for id := range n.subs[uri] {
			sessions = append(sessions, id)
		}
		n.mu.Unlock()
		if len(sessions) == 0 || n.refused(uri) {
			continue
		}
		slices.Sort(sessions)
		for _, id := range sessions {
			err := n.send(id, uri)
			if errors.Is(err, server.ErrSessionNotFound) {
				n.left(id) // a client that went away
			}
		}
	}
}

// refused says whether the mode keeps the resource at uri from this server's
// clients, who are then not told about it either.
func (n *notifier) refused(uri string) bool {
	return capabilities.RefuseSurface(declaredResource(uri), n.store.ReadOnly(), n.o.profile) != nil
}

// declaredResource is the name a resource address is declared under: itself,
// or its template.
func declaredResource(uri string) string {
	for _, tmpl := range []string{tmplMemory, tmplDiary, tmplFacts} {
		if strings.HasPrefix(uri, tmpl[:strings.Index(tmpl, "{")]) {
			return tmpl
		}
	}
	return uri
}
