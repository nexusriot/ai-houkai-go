package mcpserver

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"

	"github.com/nexusriot/ai-houkai-go/internal/capabilities"
	"github.com/nexusriot/ai-houkai-go/internal/hooks"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// A subscribed MCP client is told when a resource changed.

const fastNotify = 50 * time.Millisecond

// storeAt opens a store in dir, as another process over the same files would.
func storeAt(t *testing.T, dir, collection string, journal bool) *memory.MemoryStore {
	t.Helper()
	backend, err := vector.NewChromem(filepath.Join(dir, "s"), collection, 16)
	if err != nil {
		t.Fatalf("NewChromem: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := memory.DefaultStoreConfig(dir, collection)
	cfg.JournalEnabled = journal
	cfg.JournalPath = filepath.Join(dir, "journal.log")
	return memory.NewMemoryStore(backend, &hashEmbedder{dim: 16}, cfg)
}

func noted(t *testing.T, store *memory.MemoryStore, text string, opts memory.RememberOpts) memory.Memory {
	t.Helper()
	m, _, _, err := store.Remember(context.Background(), text, opts)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func looked(t *testing.T, w *changeWatcher, store *memory.MemoryStore) []string {
	t.Helper()
	uris, err := w.look(store)
	if err != nil {
		t.Fatal(err)
	}
	return uris
}

func sorted(uris ...string) []string {
	slices.Sort(uris)
	return uris
}

// ---- the watcher ----

func TestWatcherFirstLookIsTheStartingPoint(t *testing.T) {
	store := storeAt(t, t.TempDir(), "test", true)
	noted(t, store, "written before anybody listened", memory.RememberOpts{})
	var w changeWatcher
	if got := looked(t, &w, store); len(got) != 0 || w.cursor != store.Journal().Head() {
		t.Fatalf("first look = %v, cursor %d", got, w.cursor)
	}
}

func TestWatcherReportsWhatWasWritten(t *testing.T) {
	store := storeAt(t, t.TempDir(), "test", true)
	var w changeWatcher
	looked(t, &w, store)
	mem := noted(t, store, "something new", memory.RememberOpts{Pinned: true})
	entry, _, err := store.DiaryWrite(context.Background(), memory.DiaryEntry{Agent: "scribe", Entry: "a day"})
	if err != nil {
		t.Fatal(err)
	}
	want := sorted("houkai://memory/"+mem.ID, "houkai://memory/"+entry.ID, uriRecent, uriStats, uriWakeup,
		uriPinned, "houkai://diary/scribe")
	if got := looked(t, &w, store); !slices.Equal(got, want) {
		t.Fatalf("look = %v, want %v", got, want)
	}
	if got := looked(t, &w, store); len(got) != 0 {
		t.Fatalf("told twice: %v", got)
	}
}

func TestWatcherSeesAChangeByAnotherProcess(t *testing.T) {
	dir := t.TempDir()
	store := storeAt(t, dir, "test", true)
	var w changeWatcher
	looked(t, &w, store)
	mem := noted(t, storeAt(t, dir, "test", true), "written elsewhere", memory.RememberOpts{})
	if got := looked(t, &w, store); !slices.Contains(got, "houkai://memory/"+mem.ID) {
		t.Fatalf("look = %v", got)
	}
}

func TestWatcherAnotherCollectionIsNotThisOne(t *testing.T) {
	dir := t.TempDir()
	store := storeAt(t, dir, "test", true)
	var w changeWatcher
	looked(t, &w, store)
	noted(t, storeAt(t, dir, "other", true), "in the other collection", memory.RememberOpts{})
	if got := looked(t, &w, store); len(got) != 0 {
		t.Fatalf("look = %v", got)
	}
}

func TestWatcherANukeAndALostPlace(t *testing.T) {
	store := storeAt(t, t.TempDir(), "test", true)
	var w changeWatcher
	noted(t, store, "x", memory.RememberOpts{})
	looked(t, &w, store)
	if _, err := store.Nuke(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := looked(t, &w, store); !slices.Equal(got, fixedResources) {
		t.Fatalf("after a nuke: %v", got)
	}
	w.cursor = store.Journal().Head() + 50
	if got := looked(t, &w, store); !slices.Equal(got, fixedResources) || w.cursor != store.Journal().Head() {
		t.Fatalf("after losing the place: %v, cursor %d", got, w.cursor)
	}
}

func TestWatcherALongBacklogIsEverything(t *testing.T) {
	page, pages := notifyPage, notifyMaxPages
	notifyPage, notifyMaxPages = 2, 2
	t.Cleanup(func() { notifyPage, notifyMaxPages = page, pages })

	store := storeAt(t, t.TempDir(), "test", true)
	var w changeWatcher
	looked(t, &w, store)
	var last string
	for i := range 9 {
		last = noted(t, store, fmt.Sprintf("note %d", i), memory.RememberOpts{}).ID
	}
	got := looked(t, &w, store)
	for _, uri := range fixedResources {
		if !slices.Contains(got, uri) {
			t.Errorf("%s is missing from %v", uri, got)
		}
	}
	if slices.Contains(got, "houkai://memory/"+last) {
		t.Errorf("the backlog was read to its end: %v", got)
	}
	if w.cursor != store.Journal().Head() {
		t.Errorf("cursor = %d, head %d", w.cursor, store.Journal().Head())
	}
	if again := looked(t, &w, store); len(again) != 0 {
		t.Errorf("told twice: %v", again)
	}
}

func TestWatcherAStoreWithoutAJournal(t *testing.T) {
	quiet := storeAt(t, t.TempDir(), "test", false)
	var w changeWatcher
	looked(t, &w, quiet)
	noted(t, quiet, "unjournaled", memory.RememberOpts{})
	if got := looked(t, &w, quiet); !slices.Equal(got, fixedResources) {
		t.Fatalf("look = %v", got)
	}
}

func TestWatcherStartsAgainOnAnotherStore(t *testing.T) {
	one, two := storeAt(t, t.TempDir(), "test", true), storeAt(t, t.TempDir(), "test", true)
	var w changeWatcher
	looked(t, &w, one)
	noted(t, two, "written before the watcher came", memory.RememberOpts{})
	if got := looked(t, &w, two); len(got) != 0 || w.cursor != two.Journal().Head() {
		t.Fatalf("look = %v, cursor %d", got, w.cursor)
	}
}

// ---- settings ----

func TestNotifyInterval(t *testing.T) {
	t.Setenv(NotifyIntervalEnv, "")
	for raw, want := range map[string]time.Duration{
		"": defaultNotifyInterval, " ": defaultNotifyInterval, "0": 0,
		"2.5": 2500 * time.Millisecond, "0.001": minNotifyInterval,
	} {
		t.Setenv(NotifyIntervalEnv, raw)
		if got, err := NotifyIntervalFromEnv(); err != nil || got != want {
			t.Errorf("%q = %v, %v; want %v", raw, got, err, want)
		}
	}
	for _, bad := range []string{"soon", "-1", "nan"} {
		t.Setenv(NotifyIntervalEnv, bad)
		if _, err := NotifyIntervalFromEnv(); err == nil || !strings.Contains(err.Error(), NotifyIntervalEnv) {
			t.Errorf("%q: %v", bad, err)
		}
	}
}

func TestServeRefusesABadInterval(t *testing.T) {
	t.Setenv(NotifyIntervalEnv, "soon")
	err := Serve(newTestStore(t), "/p", "test", capabilities.ProfileFull, hooks.Config{})
	if err == nil || !strings.Contains(err.Error(), NotifyIntervalEnv) {
		t.Fatalf("Serve = %v", err)
	}
}

func TestNotifierCountsItsSubscriptions(t *testing.T) {
	n := &notifier{interval: time.Hour, subs: map[string]map[string]bool{}, o: &options{lock: &sync.Mutex{}},
		store: newTestStore(t)}
	defer n.Close()
	n.subscribe("one", uriRecent)
	n.subscribe("one", uriRecent)
	n.subscribe("two", uriRecent)
	if len(n.subs[uriRecent]) != 2 {
		t.Fatalf("subs = %v", n.subs)
	}
	n.unsubscribe("one", uriRecent)
	n.unsubscribe("one", uriRecent)
	if !n.wanted() {
		t.Fatal("two still listens")
	}
	n.unsubscribe("two", uriRecent)
	if n.wanted() || len(n.subs) != 0 {
		t.Fatalf("subs = %v", n.subs)
	}
}

// ---- over the protocol ----

// session is a connected client: what the server sends it arrives on told.
type session struct {
	id    string
	told  chan mcp.JSONRPCNotification
	ready atomic.Bool
}

func (c *session) SessionID() string                                   { return c.id }
func (c *session) NotificationChannel() chan<- mcp.JSONRPCNotification { return c.told }
func (c *session) Initialize()                                         { c.ready.Store(true) }
func (c *session) Initialized() bool                                   { return c.ready.Load() }

// notifying is a server that looks at the feed often, with its notifier.
type notifying struct {
	t     *testing.T
	s     *server.MCPServer
	n     *notifier
	store *memory.MemoryStore
	dir   string
}

func notifyingServer(t *testing.T, opts ...Option) *notifying {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	return notifyingOver(t, storeAt(t, dir, "notify", true), dir, opts...)
}

func notifyingOver(t *testing.T, store *memory.MemoryStore, dir string, opts ...Option) *notifying {
	t.Helper()
	srv := &notifying{t: t, store: store, dir: dir}
	opts = append([]Option{WithNotifyInterval(fastNotify), notifierInto(&srv.n)}, opts...)
	srv.s = New(store, dir, "notify", opts...)
	t.Cleanup(srv.n.Close)
	return srv
}

func (srv *notifying) connect(id string) *session {
	srv.t.Helper()
	c := &session{id: id, told: make(chan mcp.JSONRPCNotification, 100)}
	if err := srv.s.RegisterSession(context.Background(), c); err != nil {
		srv.t.Fatal(err)
	}
	c.Initialize()
	srv.t.Cleanup(func() { srv.leave(c) })
	return c
}

func (srv *notifying) leave(c *session) {
	srv.s.UnregisterSession(context.Background(), c.id)
}

func (srv *notifying) request(c *session, method, uri string) {
	srv.t.Helper()
	raw, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method,
		"params": map[string]any{"uri": uri}})
	reply, _ := json.Marshal(srv.s.HandleMessage(srv.s.WithContext(context.Background(), c), raw))
	if strings.Contains(string(reply), `"error"`) {
		srv.t.Fatalf("%s %s: %s", method, uri, reply)
	}
}

// subscribe asks for the addresses and waits for the watcher to take its
// place in the feed, as a client waits for the answer.
func (srv *notifying) subscribe(c *session, uris ...string) {
	srv.t.Helper()
	before := srv.n.looks.Load()
	for _, uri := range uris {
		srv.request(c, "resources/subscribe", uri)
	}
	srv.settled(before)
}

// settled waits for a look that began after the count was taken.
func (srv *notifying) settled(before int64) {
	srv.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for srv.n.looks.Load() < before+2 && !(before == 0 && srv.n.looks.Load() == 1) {
		if time.Now().After(deadline) {
			srv.t.Fatal("the watcher did not look at the feed")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (srv *notifying) unsubscribe(c *session, uris ...string) {
	srv.t.Helper()
	for _, uri := range uris {
		srv.request(c, "resources/unsubscribe", uri)
	}
}

// heard is the next count addresses the client is told, fewer when they do
// not come in time.
func (c *session) heard(t *testing.T, count int, within time.Duration) []string {
	t.Helper()
	got := []string{}
	timeout := time.After(within)
	for len(got) < count {
		select {
		case note := <-c.told:
			if note.Method != "notifications/resources/updated" {
				t.Fatalf("told %s", note.Method)
			}
			uri, _ := note.Params.AdditionalFields["uri"].(string)
			if len(note.Params.AdditionalFields) != 1 || uri == "" {
				t.Fatalf("told %+v", note.Params)
			}
			got = append(got, uri)
		case <-timeout:
			return got
		}
	}
	return got
}

// quiet says nothing is told for a while.
func (c *session) quiet(t *testing.T) {
	t.Helper()
	if got := c.heard(t, 1, 6*fastNotify); len(got) != 0 {
		t.Fatalf("told %v", got)
	}
}

func TestSubscribingIsOffered(t *testing.T) {
	srv := notifyingServer(t)
	var hello struct {
		Capabilities struct {
			Resources map[string]any `json:"resources"`
		} `json:"capabilities"`
	}
	if e := rpc(t, srv.s, "initialize", map[string]any{"protocolVersion": mcp.LATEST_PROTOCOL_VERSION,
		"clientInfo": map[string]any{"name": "t", "version": "0"}, "capabilities": map[string]any{}}, &hello); e != nil {
		t.Fatal(e.Message)
	}
	if r := hello.Capabilities.Resources; r["subscribe"] != true || r["listChanged"] != nil {
		t.Fatalf("resources = %v", r)
	}
}

func TestSubscriberIsToldOfWhatItAskedAbout(t *testing.T) {
	srv := notifyingServer(t)
	c := srv.connect("one")
	srv.subscribe(c, uriRecent, uriPinned)
	callTool(t, srv.s, "remember", map[string]any{"text": "an ordinary note"})
	if got := c.heard(t, 1, 5*time.Second); !slices.Equal(got, []string{uriRecent}) {
		t.Fatalf("first = %v", got)
	}
	c.quiet(t) // stats and wakeup changed too, and were not asked about
	callTool(t, srv.s, "remember", map[string]any{"text": "a standing rule", "pinned": true})
	if got := sorted(c.heard(t, 2, 5*time.Second)...); !slices.Equal(got, sorted(uriRecent, uriPinned)) {
		t.Fatalf("second = %v", got)
	}
}

func TestOneMemoryCanBeFollowed(t *testing.T) {
	srv := notifyingServer(t)
	c := srv.connect("one")
	mid := callTool(t, srv.s, "remember", map[string]any{"text": "first wording"})["id"].(string)
	other := callTool(t, srv.s, "remember", map[string]any{"text": "another memory"})["id"].(string)
	srv.subscribe(c, "houkai://memory/"+mid)
	callTool(t, srv.s, "edit", map[string]any{"memory_id": other, "importance": 0.9})
	callTool(t, srv.s, "edit", map[string]any{"memory_id": mid, "text": "second wording"})
	told := c.heard(t, 1, 5*time.Second)
	if !slices.Equal(told, []string{"houkai://memory/" + mid}) {
		t.Fatalf("told %v", told)
	}
	if text, _ := readResource(t, srv.s, told[0]); !strings.Contains(text, "second wording") {
		t.Fatalf("read %s", text)
	}
	c.quiet(t)
}

func TestChangeMadeOutsideTheServerIsToldToo(t *testing.T) {
	srv := notifyingServer(t)
	c := srv.connect("one")
	callTool(t, srv.s, "stats", map[string]any{})
	srv.subscribe(c, uriStats)
	noted(t, storeAt(t, srv.dir, "notify", true), "written by the CLI", memory.RememberOpts{})
	if got := c.heard(t, 1, 5*time.Second); !slices.Equal(got, []string{uriStats}) {
		t.Fatalf("told %v", got)
	}
}

func TestWhatHappenedBeforeListeningIsNotReplayed(t *testing.T) {
	srv := notifyingServer(t)
	c := srv.connect("one")
	callTool(t, srv.s, "remember", map[string]any{"text": "old news"})
	srv.subscribe(c, uriRecent)
	c.quiet(t)
}

// Where an earlier listener left the watcher must not matter to the next one,
// however soon after the write they come.
func TestNorWhenAnEarlierListenerLeft(t *testing.T) {
	srv := notifyingServer(t)
	earlier := srv.connect("earlier")
	srv.subscribe(earlier, uriRecent)
	srv.unsubscribe(earlier, uriRecent)
	callTool(t, srv.s, "remember", map[string]any{"text": "old news"})
	c := srv.connect("one")
	srv.subscribe(c, uriRecent)
	c.quiet(t)
	earlier.quiet(t)
	callTool(t, srv.s, "remember", map[string]any{"text": "news"})
	if got := c.heard(t, 1, 5*time.Second); !slices.Equal(got, []string{uriRecent}) {
		t.Fatalf("told %v", got)
	}
}

func TestTwoClientsEachGetTheirs(t *testing.T) {
	srv := notifyingServer(t)
	one, two := srv.connect("one"), srv.connect("two")
	srv.subscribe(one, uriRecent)
	srv.subscribe(two, uriStats)
	callTool(t, srv.s, "remember", map[string]any{"text": "seen by both"})
	first, second := one.heard(t, 1, 5*time.Second), two.heard(t, 1, 5*time.Second)
	if !slices.Equal(first, []string{uriRecent}) || !slices.Equal(second, []string{uriStats}) {
		t.Fatalf("told %v and %v", first, second)
	}
	one.quiet(t)
}

func TestSubscribeThenUnsubscribe(t *testing.T) {
	srv := notifyingServer(t)
	c := srv.connect("one")
	srv.subscribe(c, uriRecent)
	made := callTool(t, srv.s, "remember", map[string]any{"text": "told once"})
	if got := c.heard(t, 1, 5*time.Second); !slices.Equal(got, []string{uriRecent}) {
		t.Fatalf("told %v", got)
	}
	srv.unsubscribe(c, uriRecent)
	callTool(t, srv.s, "forget", map[string]any{"memory_id": made["id"]})
	c.quiet(t)
	if srv.n.wanted() {
		t.Fatal("still wanted")
	}
}

func TestSwitchedOffItDoesNotWatch(t *testing.T) {
	srv := notifyingServer(t, WithNotifyInterval(0))
	c := srv.connect("one")
	srv.request(c, "resources/subscribe", uriRecent)
	callTool(t, srv.s, "remember", map[string]any{"text": "nobody is told"})
	c.quiet(t)
	if srv.n.wanted() || srv.n.looks.Load() != 0 {
		t.Fatalf("watched: %d looks", srv.n.looks.Load())
	}
}

func TestIntervalComesFromTheEnvironment(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	for raw, want := range map[string]time.Duration{"0.2": 200 * time.Millisecond, "0": 0, "soon": 0, "": time.Second} {
		t.Setenv(NotifyIntervalEnv, raw)
		var n *notifier
		New(newTestStore(t), "/p", "test", notifierInto(&n))
		if n.interval != want {
			t.Errorf("%q: interval = %v, want %v", raw, n.interval, want)
		}
	}
}

func TestNobodyListeningCostsNothing(t *testing.T) {
	srv := notifyingServer(t)
	c := srv.connect("one")
	before := runtime.NumGoroutine()
	callTool(t, srv.s, "remember", map[string]any{"text": "nobody is told"})
	time.Sleep(3 * fastNotify)
	if srv.n.looks.Load() != 0 || srv.n.current != nil || len(c.told) != 0 {
		t.Fatalf("looked %d times with nobody subscribed", srv.n.looks.Load())
	}
	if now := runtime.NumGoroutine(); now > before {
		t.Fatalf("goroutines: %d before, %d now", before, now)
	}
}

// idle waits for the watcher's goroutine to end.
func (srv *notifying) idle() {
	srv.t.Helper()
	done := make(chan struct{})
	go func() { srv.n.running.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		srv.t.Fatal("the watcher is still running")
	}
}

func TestWatcherStopsWhenTheLastListenerLeaves(t *testing.T) {
	srv := notifyingServer(t)
	one, two := srv.connect("one"), srv.connect("two")
	srv.subscribe(one, uriRecent, uriStats)
	srv.subscribe(two, uriRecent)
	srv.unsubscribe(one, uriRecent)
	srv.unsubscribe(one, uriStats)
	if !srv.n.wanted() {
		t.Fatal("two still listens")
	}
	srv.unsubscribe(two, uriRecent)
	if srv.n.wanted() {
		t.Fatal("still wanted")
	}
	srv.idle()
	looks := srv.n.looks.Load()
	callTool(t, srv.s, "remember", map[string]any{"text": "nobody is told"})
	time.Sleep(3 * fastNotify)
	if srv.n.looks.Load() != looks {
		t.Fatal("the feed was read with nobody subscribed")
	}
}

func TestClientThatLeftIsForgotten(t *testing.T) {
	srv := notifyingServer(t)
	c := srv.connect("one")
	srv.subscribe(c, uriStats, "houkai://memory/x")
	srv.leave(c)
	if srv.n.wanted() {
		t.Fatal("still wanted")
	}
	srv.idle()
}

// A client that went without the server being told: its leaving is found out
// when it is told of a change, and the others still hear of this address and
// of the ones after it.
func TestClientThatLeavesWhileBeingTold(t *testing.T) {
	srv := notifyingServer(t)
	told := []string{}
	srv.n.send = func(id, uri string) error {
		if id == "leaving" {
			return fmt.Errorf("gone: %w", server.ErrSessionNotFound)
		}
		told = append(told, uri)
		return nil
	}
	srv.n.subscribe("leaving", uriRecent)
	srv.n.subscribe("leaving", uriStats)
	srv.n.subscribe("staying", uriRecent)
	srv.n.subscribe("staying", uriStats)
	srv.n.publish(srv.n.current, []string{uriRecent, uriStats})
	if !slices.Equal(told, []string{uriRecent, uriStats}) {
		t.Fatalf("told %v", told)
	}
	if srv.n.subs[uriRecent]["leaving"] || srv.n.subs[uriStats]["leaving"] || !srv.n.subs[uriStats]["staying"] {
		t.Fatalf("subs = %v", srv.n.subs)
	}
}

func TestNumberOfAddressesKeptIsBounded(t *testing.T) {
	kept := notifyMaxURIs
	notifyMaxURIs = 3
	t.Cleanup(func() { notifyMaxURIs = kept })

	srv := notifyingServer(t)
	c := srv.connect("one")
	for i := range 8 {
		srv.request(c, "resources/subscribe", fmt.Sprintf("houkai://memory/%d", i))
	}
	if len(srv.n.subs) != 3 {
		t.Fatalf("kept %d", len(srv.n.subs))
	}
	// One already kept can still be joined.
	srv.request(srv.connect("two"), "resources/subscribe", "houkai://memory/0")
	srv.unsubscribe(c, "houkai://memory/1", "houkai://memory/never")
	if len(srv.n.subs) != 2 || len(srv.n.subs["houkai://memory/0"]) != 2 {
		t.Fatalf("subs = %v", srv.n.subs)
	}
}

// ---- the mode ----

func TestProfileHidesWhatItDoesNotOffer(t *testing.T) {
	srv := notifyingServer(t, WithProfile(capabilities.ProfileCore))
	c := srv.connect("one")
	mem := noted(t, srv.store, "kept before", memory.RememberOpts{})
	srv.subscribe(c, uriPinned, uriRecent, uriStats, "houkai://memory/"+mem.ID)
	pinned := true
	if _, err := srv.store.Edit(context.Background(), mem.ID, memory.EditOpts{Pinned: &pinned}); err != nil {
		t.Fatal(err)
	}
	if got := c.heard(t, 1, 5*time.Second); !slices.Equal(got, []string{uriPinned}) {
		t.Fatalf("told %v", got)
	}
	c.quiet(t)
}

func TestReadOnlyServerStillTells(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	dir := t.TempDir()
	store := storeAt(t, dir, "notify", true)
	store.EnterReadOnly()
	srv := notifyingOver(t, store, dir)
	c := srv.connect("one")
	srv.subscribe(c, uriRecent)
	noted(t, storeAt(t, dir, "notify", true), "written by somebody who may", memory.RememberOpts{})
	if got := c.heard(t, 1, 5*time.Second); !slices.Equal(got, []string{uriRecent}) {
		t.Fatalf("told %v", got)
	}
}

func TestDeclaredResource(t *testing.T) {
	for uri, want := range map[string]string{
		uriPinned: uriPinned, "houkai://memory/abc": tmplMemory, "houkai://diary/a%20b": tmplDiary,
		"houkai://facts/Jane": tmplFacts, "file:///etc/passwd": "file:///etc/passwd",
	} {
		if got := declaredResource(uri); got != want {
			t.Errorf("%s is declared as %s, want %s", uri, got, want)
		}
	}
}

// ---- shutting down ----

func TestCloseEndsTheWatcher(t *testing.T) {
	srv := notifyingServer(t)
	c := srv.connect("one")
	before := runtime.NumGoroutine()
	srv.subscribe(c, uriRecent, uriStats)
	srv.n.Close()
	srv.n.Close()
	srv.idle()
	// Closed for good: a late subscription starts nothing.
	srv.request(c, "resources/subscribe", uriRecent)
	if srv.n.wanted() || srv.n.current != nil {
		t.Fatal("watching after Close")
	}
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > before {
		if time.Now().After(deadline) {
			t.Fatalf("goroutines: %d before, %d now", before, runtime.NumGoroutine())
		}
		time.Sleep(10 * time.Millisecond)
	}
	var none *notifier
	none.Close()
}

// Close while a tool call holds the store: the watcher is let go, not left
// waiting for the lock for ever.
func TestCloseWhileTheStoreIsBusy(t *testing.T) {
	var lock sync.Mutex
	srv := notifyingServer(t, WithStoreLock(&lock))
	c := srv.connect("one")
	srv.subscribe(c, uriRecent)
	lock.Lock()
	time.Sleep(2 * fastNotify) // the watcher is now waiting for the store
	closed := make(chan struct{})
	go func() { srv.n.Close(); close(closed) }()
	time.Sleep(fastNotify)
	looks := srv.n.looks.Load()
	lock.Unlock()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not return")
	}
	if srv.n.looks.Load() != looks {
		t.Fatal("the store was read after Close")
	}
}

// The transport the server is run with: subscribe over stdio, be told, and
// leave nothing running when the client hangs up.
func TestNotificationsOverStdio(t *testing.T) {
	srv := notifyingServer(t)
	in, toServer := io.Pipe()
	fromServer, out := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	served := make(chan error, 1)
	go func() {
		served <- server.NewStdioServer(srv.s).Listen(ctx, in, out)
		out.Close()
	}()

	lines := make(chan map[string]any, 16)
	go func() {
		defer close(lines)
		scanner := bufio.NewScanner(fromServer)
		scanner.Buffer(make([]byte, 1<<20), 1<<20)
		for scanner.Scan() {
			var msg map[string]any
			if json.Unmarshal(scanner.Bytes(), &msg) == nil {
				lines <- msg
			}
		}
	}()
	next := func() map[string]any {
		t.Helper()
		select {
		case msg, ok := <-lines:
			if !ok {
				t.Fatal("the server hung up")
			}
			return msg
		case <-time.After(5 * time.Second):
			t.Fatal("no answer")
			return nil
		}
	}
	say := func(msg map[string]any) {
		t.Helper()
		msg["jsonrpc"] = "2.0"
		raw, _ := json.Marshal(msg)
		if _, err := toServer.Write(append(raw, '\n')); err != nil {
			t.Fatal(err)
		}
	}

	say(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{
		"protocolVersion": mcp.LATEST_PROTOCOL_VERSION, "capabilities": map[string]any{},
		"clientInfo": map[string]any{"name": "t", "version": "0"}}})
	hello := next()
	resources := hello["result"].(map[string]any)["capabilities"].(map[string]any)["resources"].(map[string]any)
	if resources["subscribe"] != true {
		t.Fatalf("capabilities = %v", resources)
	}
	say(map[string]any{"method": "notifications/initialized"})
	before := srv.n.looks.Load()
	say(map[string]any{"id": 2, "method": "resources/subscribe", "params": map[string]any{"uri": uriRecent}})
	if answer := next(); answer["error"] != nil || answer["id"] != 2.0 {
		t.Fatalf("subscribe: %v", answer)
	}
	srv.settled(before)

	noted(t, storeAt(t, srv.dir, "notify", true), "written by the CLI", memory.RememberOpts{})
	note := next()
	if note["method"] != "notifications/resources/updated" || note["id"] != nil ||
		note["params"].(map[string]any)["uri"] != uriRecent {
		t.Fatalf("told %v", note)
	}

	toServer.Close()
	select {
	case err := <-served:
		if err != nil && err != io.EOF {
			t.Fatalf("Listen: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server did not stop")
	}
	if srv.n.wanted() {
		t.Fatal("the client left and is still watched for")
	}
	srv.idle()
}
