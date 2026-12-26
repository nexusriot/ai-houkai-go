package parity

// The HTTP client (package client) against the manifest and against the
// server itself: a method for every route, and every method understood by the
// handler it calls.

import (
	"context"
	"errors"
	"hash/fnv"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/nexusriot/ai-houkai-go/client"
	"github.com/nexusriot/ai-houkai-go/internal/httpserver"
	"github.com/nexusriot/ai-houkai-go/internal/memory"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

const clientToken = "s3cret-token"

// Methods of the client that are not a route.
var clientHelpers = map[string]bool{"Do": true, "BaseURL": true, "String": true}

// wordEmbedder places texts that share words near each other, which is all
// the round trip needs of a model.
type wordEmbedder struct{}

func (wordEmbedder) Dim() int { return 64 }

func (wordEmbedder) Embed(_ context.Context, texts []string) ([][]float32, error) {
	out := make([][]float32, len(texts))
	for i, text := range texts {
		v := make([]float32, 64)
		for _, word := range strings.Fields(strings.ToLower(text)) {
			h := fnv.New32a()
			h.Write([]byte(strings.Trim(word, ".,:;!?")))
			v[h.Sum32()%64]++
		}
		var norm float64
		for _, x := range v {
			norm += float64(x * x)
		}
		if norm == 0 {
			v[0], norm = 1, 1
		}
		for j := range v {
			v[j] = float32(float64(v[j]) / math.Sqrt(norm))
		}
		out[i] = v
	}
	return out, nil
}

// recorder notes the method and path of every request the client sends.
type recorder struct {
	mu   sync.Mutex
	used []string
}

func (r *recorder) RoundTrip(req *http.Request) (*http.Response, error) {
	r.mu.Lock()
	r.used = append(r.used, req.Method+" "+req.URL.EscapedPath())
	r.mu.Unlock()
	return http.DefaultTransport.RoundTrip(req)
}

// liveClient serves a fresh store over the real handler and returns a client
// for it. token is the server's; the client is given clientToken's value only
// when the server has one.
func liveClient(t *testing.T, token string, opts ...client.Option) (*client.Client, *memory.MemoryStore, *httptest.Server) {
	t.Helper()
	return liveClientWith(t, token, nil, opts...)
}

// liveClientWith is liveClient over a store whose settings configure changed.
func liveClientWith(t *testing.T, token string, configure func(*memory.StoreConfig), opts ...client.Option) (*client.Client, *memory.MemoryStore, *httptest.Server) {
	t.Helper()
	dir := t.TempDir()
	backend, err := vector.NewChromem(filepath.Join(dir, "s"), "client", 64)
	if err != nil {
		t.Fatalf("NewChromem: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	cfg := memory.DefaultStoreConfig(dir, "client")
	if configure != nil {
		configure(&cfg)
	}
	store, err := memory.OpenMemoryStore(backend, wordEmbedder{}, cfg)
	if err != nil {
		t.Fatalf("OpenMemoryStore: %v", err)
	}
	ts := httptest.NewServer(httpserver.New(store, dir, "client", token).Handler())
	t.Cleanup(ts.Close)
	if token != "" {
		opts = append([]client.Option{client.WithToken(token)}, opts...)
	}
	c, err := client.New(ts.URL, opts...)
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	return c, store, ts
}

func TestClientRouteTableIsTheManifest(t *testing.T) {
	m := loadManifest(t)
	var routes []string
	for _, route := range client.Routes {
		routes = append(routes, route)
	}
	sort.Strings(routes)
	want := append([]string(nil), m.HTTPRoutes...)
	sort.Strings(want)
	if !reflect.DeepEqual(routes, want) {
		t.Errorf("client.Routes and parity.json http_routes differ:\n missing a method: %v\n not in the manifest: %v",
			minus(want, routes), minus(routes, want))
	}
}

func minus(a, b []string) []string {
	in := map[string]bool{}
	for _, s := range b {
		in[s] = true
	}
	var out []string
	for _, s := range a {
		if !in[s] {
			out = append(out, s)
		}
	}
	return out
}

func TestClientEveryEntryIsAMethodAndEveryMethodAnEntry(t *testing.T) {
	typ := reflect.TypeOf(&client.Client{})
	ctxType := reflect.TypeOf((*context.Context)(nil)).Elem()
	errType := reflect.TypeOf((*error)(nil)).Elem()
	methods := map[string]bool{}
	for i := 0; i < typ.NumMethod(); i++ {
		method := typ.Method(i)
		if clientHelpers[method.Name] {
			continue
		}
		methods[method.Name] = true
		if _, ok := client.Routes[method.Name]; !ok {
			t.Errorf("client.%s is not in client.Routes", method.Name)
		}
		// Context on every call, and an error from every call.
		fn := method.Type
		if fn.NumIn() < 2 || fn.In(1) != ctxType {
			t.Errorf("client.%s does not take a context first", method.Name)
		}
		if fn.NumOut() != 2 || fn.Out(1) != errType {
			t.Errorf("client.%s does not return (answer, error)", method.Name)
		}
	}
	for name := range client.Routes {
		if !methods[name] {
			t.Errorf("client.Routes names %s, which is not a method of the client", name)
		}
	}
}

func TestClientMethodsAreNamedAsTheToolsAre(t *testing.T) {
	tools := map[string]bool{}
	for _, tool := range loadManifest(t).MCPTools {
		tools[strings.ReplaceAll(tool, "_", "")] = true
	}
	own := map[string]bool{"Health": true, "RecallGet": true} // a probe, the GET twin
	for name := range client.Routes {
		if !own[name] && !tools[strings.ToLower(name)] {
			t.Errorf("client.%s is named after no MCP tool", name)
		}
	}
}

// routePattern turns "GET /memories/{id}/at" into an expression for the
// requests that reach it.
func routePattern(route string) *regexp.Regexp {
	var b strings.Builder
	for _, part := range regexp.MustCompile(`\{[a-z]+\}|[^{]+`).FindAllString(route, -1) {
		if strings.HasPrefix(part, "{") {
			b.WriteString(`[^/]+`)
		} else {
			b.WriteString(regexp.QuoteMeta(part))
		}
	}
	return regexp.MustCompile("^" + b.String() + "$")
}

func TestClientEveryRouteAnswers(t *testing.T) {
	m := loadManifest(t)
	rec := &recorder{}
	c, store, ts := liveClient(t, clientToken, client.WithTransport(rec))
	ctx := context.Background()

	ok := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("%v", err)
		}
	}
	check := func(what string, cond bool) {
		t.Helper()
		if !cond {
			t.Fatalf("%s", what)
		}
	}
	first, err := c.Remember(ctx, "The staging cluster runs in Frankfurt", &client.RememberOptions{Tags: []string{"infra"}})
	ok(err)
	check("remember reports what it stored", first.Stored && first.ID != "" && reflect.DeepEqual(first.Tags, []string{"infra"}))
	a := first.ID
	second, err := c.Remember(ctx, "Backups go to the Dublin bucket", &client.RememberOptions{Pinned: true})
	ok(err)
	b := second.ID
	many, err := c.RememberMany(ctx, []client.RememberItem{
		{Text: "Ticket 0: fix search"}, {Text: "Ticket 1: rotate the keys"}, {Text: "Ticket 2: archive old logs"}}, nil)
	ok(err)
	check("remember_many stores the batch", many.Stored == 3 && len(many.Memories) == 3)
	cID, dID, eID := many.Memories[0].ID, many.Memories[1].ID, many.Memories[2].ID

	health, err := c.Health(ctx)
	ok(err)
	ready, err := c.Ready(ctx)
	ok(err)
	check("health and ready", health.Status == "ok" && health.Count == 5 && ready.Ready && ready.Checks != nil)
	stats, err := c.Stats(ctx)
	ok(err)
	check("stats counts the memories", stats["count"] == 5.0 && stats["total"] == 5.0)
	metrics, err := c.Metrics(ctx, "")
	ok(err)
	check("metrics as JSON", len(metrics.Values) > 0 && metrics.Text == "")
	metrics, err = c.Metrics(ctx, "prometheus")
	ok(err)
	check("metrics for Prometheus", strings.HasPrefix(metrics.Text, "#") && metrics.Values == nil)

	got, err := c.Get(ctx, a)
	ok(err)
	check("get returns the memory", got != nil && strings.HasPrefix(got.Text, "The staging") && got.Trust != "")
	nobody, err := c.Get(ctx, "nobody")
	check("get of an unknown id is nil, not an error", nobody == nil && err == nil)
	recent, err := c.ListRecent(ctx, &client.ListOptions{Limit: 2})
	ok(err)
	check("list_recent honours limit", len(recent.Memories) == 2)
	edited, err := c.Edit(ctx, a, &client.EditOptions{Importance: client.Ptr(0.9)})
	ok(err)
	check("edit returns the changed memory", math.Abs(edited.Importance-0.9) < 1e-6)

	found, err := c.Recall(ctx, "staging cluster", &client.RecallOptions{K: 2, Mode: "hybrid"})
	ok(err)
	check("recall finds the memory", len(found.Results) > 0 && found.Results[0].ID == a && found.Results[0].Score > 0)
	found, err = c.RecallGet(ctx, "staging cluster", &client.RecallOptions{K: 1, Explain: true})
	ok(err)
	check("recall over GET explains itself", len(found.Results) == 1 && found.Results[0].Explain != nil)
	pack, err := c.RecallPack(ctx, "backups", &client.PackOptions{TokenBudget: 200})
	ok(err)
	check("recall_pack returns a block", pack.Text != "" && pack.Budget == 200 && len(pack.Items) > 0)
	pack, err = c.AutoContext(ctx, "Move the staging cluster", nil)
	ok(err)
	check("auto_context says what it searched for", pack.Text != "" && len(pack.Queries) > 0)

	rated, err := c.Feedback(ctx, []string{a}, "helpful", nil)
	ok(err)
	check("feedback reports the rated", len(rated["rated"].([]any)) == 1)
	gap, err := c.GapOpen(ctx, "who owns the billing service", nil)
	ok(err)
	check("gap_open opens a gap", gap.New && gap.Status == "open")
	gaps, err := c.GapList(ctx, nil)
	ok(err)
	check("gap_list counts it", gaps.Open == 1 && len(gaps.Gaps) == 1)
	gap, err = c.GapResolve(ctx, gap.ID, a)
	ok(err)
	check("gap_resolve names the answer", gap.AnsweredBy == a && gap.Status == "resolved")

	_, err = c.Link(ctx, a, b, "")
	ok(err)
	near, err := c.Neighbors(ctx, b, &client.NeighborsOptions{Direction: "in"})
	ok(err)
	check("neighbors follows the link back", len(near.Neighbors) == 1 && near.Neighbors[0].ID == a && near.Neighbors[0].Rel != "")
	_, err = c.Subgraph(ctx, []string{a}, nil)
	ok(err)
	_, err = c.FindPath(ctx, b, a, nil)
	ok(err)
	_, err = c.Unlink(ctx, a, b, "")
	ok(err)
	_, err = c.Supersede(ctx, cID, dID)
	ok(err)
	_, err = c.Restore(ctx, cID)
	ok(err)
	merged, err := c.Merge(ctx, dID, eID, nil)
	ok(err)
	check("merge returns the target", merged.ID == dID && strings.Contains(merged.Text, "archive old logs"))
	_, err = c.FindConflicts(ctx, nil)
	ok(err)

	tags, err := c.ListTags(ctx, nil)
	ok(err)
	check("list_tags lists the tag", len(tags["tags"].([]any)) > 0)
	_, err = c.RenameTag(ctx, "infra", "ops")
	ok(err)
	_, err = c.MergeTags(ctx, []string{"ops"}, "infra")
	ok(err)
	_, err = c.DeleteTag(ctx, "infra")
	ok(err)

	_, err = c.Trash(ctx, cID)
	ok(err)
	trashed, err := c.TrashList(ctx)
	ok(err)
	check("trash_list lists it", len(trashed["entries"].([]any)) == 1)
	back, err := c.TrashRestore(ctx, cID)
	ok(err)
	check("trash_restore returns the memory", back.ID == cID)
	_, err = c.TrashPurge(ctx, &client.TrashPurgeOptions{OlderThanDays: client.Ptr(1.0)})
	ok(err)

	_, err = c.Ingest(ctx, "# A\n\nA paragraph long enough to be kept as a chunk.", "text:doc", nil)
	ok(err)
	sources, err := c.ListSources(ctx, "")
	ok(err)
	check("list_sources lists the source", len(sources["sources"].([]any)) == 1)
	gone, err := c.ForgetSource(ctx, "text:doc", &client.ForgetSourceOptions{DryRun: client.Ptr(false)})
	ok(err)
	check("forget_source removes when told to", gone["dry_run"] == false && gone["removed"] != nil)
	_, err = c.Checkpoint(ctx, []client.RememberItem{{Text: "Chose Terraform"}},
		&client.CheckpointOptions{Diary: &client.DiaryEntry{Agent: "x", Entry: "day"}})
	ok(err)
	entry, err := c.DiaryWrite(ctx, "x", "more", nil)
	ok(err)
	check("diary_write stores an entry", entry.Stored && entry.ID != "")
	diary, err := c.DiaryRead(ctx, "x", nil)
	ok(err)
	check("diary_read returns both entries", len(diary["entries"].([]any)) == 2)
	wake, err := c.Wakeup(ctx, nil)
	ok(err)
	pinned := false
	for _, item := range wake.Items {
		pinned = pinned || item.ID == b
	}
	check("wakeup carries the pinned memory", pinned)
	_, err = c.SpoolStatus(ctx)
	ok(err)
	plan, err := c.SuggestLinks(ctx, nil)
	ok(err)
	_, err = c.ApplyLinks(ctx, plan, false)
	ok(err)

	_, err = c.FactAssert(ctx, "staging", "located_in", "Paris", nil)
	ok(err)
	facts, err := c.FactQuery(ctx, &client.FactQueryOptions{Subject: "staging"})
	ok(err)
	check("fact_query finds the fact", len(facts) > 0)
	_, err = c.FactTimeline(ctx, "staging", nil)
	ok(err)
	retracted, err := c.FactRetract(ctx, "staging", "located_in", nil)
	ok(err)
	check("fact_retract ends it", retracted["retracted"] == 1.0)

	history, err := c.History(ctx, a)
	ok(err)
	check("history is the memory's journal", history.ID == a && len(history.History) >= 2 && history.History[0].Op != "")
	_, err = c.Versions(ctx, a)
	ok(err)
	now := float64(time.Now().UnixNano()) / 1e9
	state, err := c.StateAt(ctx, now)
	ok(err)
	check("state_at lists the store", state.Count > 0 && len(state.Memories) == state.Count)
	then, err := c.GetAt(ctx, a, now)
	ok(err)
	check("get_at returns the memory as it was", then.ID == a)
	_, err = c.GetAt(ctx, a, "2001-01-01")
	check("get_at before the memory existed is a 404", client.IsNotFound(err))
	tail, err := c.JournalTail(ctx, &client.JournalOptions{N: 3})
	ok(err)
	check("journal_tail honours n", tail.Count == 3 && len(tail.Entries) == 3 && tail.Entries[2].Seq > 0)
	page, err := c.Changes(ctx, 0, &client.ChangesOptions{Limit: 5})
	ok(err)
	check("changes pages from the start", len(page.Changes) == 5 && page.Next > 0 && page.Head >= page.Next)
	idle, err := c.Changes(ctx, page.Head, &client.ChangesOptions{Wait: 0.05})
	ok(err)
	check("nothing after the head", len(idle.Changes) == 0)
	scratch, err := c.Remember(ctx, "to be undone", nil)
	ok(err)
	undone, err := c.Undo(ctx, &client.UndoOptions{MemoryID: scratch.ID})
	ok(err)
	check("undo reverses the write", undone["ok"] == true && undone["id"] == scratch.ID)

	archive := filepath.Join(t.TempDir(), "x.ahkai")
	exported, err := c.Export(ctx, archive, nil)
	ok(err)
	check("export counts what it wrote", exported["count"].(float64) > 0)
	_, err = c.Import(ctx, archive, &client.ImportOptions{OnConflict: "skip"})
	ok(err)
	backedUp, err := c.Backup(ctx, &client.BackupOptions{Path: filepath.Join(t.TempDir(), "backup")})
	ok(err)
	_, statErr := os.Stat(filepath.Join(backedUp["path"].(string), "manifest.json"))
	check("backup wrote a complete backup", statErr == nil && len(backedUp["collections"].([]any)) == 1)
	_, err = c.PurgeExpired(ctx, true)
	ok(err)
	_, err = c.PIIScan(ctx, &client.PIIScanOptions{Limit: 5})
	ok(err)
	_, err = c.CompactJournal(ctx, &client.CompactOptions{KeepDays: client.Ptr(30.0)})
	ok(err)
	carol, err := client.New(ts.URL, client.WithToken(clientToken), client.WithOwner("carol"))
	ok(err)
	hers, err := carol.Remember(ctx, "carol keeps a note of her own", nil)
	ok(err)
	counted, err := c.EraseScope(ctx, &client.EraseOptions{OwnerID: "carol"})
	ok(err)
	check("erase_scope counts first", counted["applied"] == false && counted["memories"] == 1.0)
	_, err = c.EraseScope(ctx, &client.EraseOptions{OwnerID: "carol", Apply: true})
	check("erase_scope does not apply unconfirmed", statusIs(err, 400))
	erased, err := c.EraseScope(ctx, &client.EraseOptions{OwnerID: "carol", Apply: true, Confirm: "ERASE"})
	ok(err)
	check("erase_scope erases and says so", erased["applied"] == true && erased["memories"] == 1.0 && erased["complete"] == true)
	gone2, err := carol.Get(ctx, hers.ID)
	check("what was erased is gone", gone2 == nil && err == nil)
	forgotten, err := c.Forget(ctx, a)
	ok(err)
	check("forget names what it forgot", forgotten["forgotten"] == true && forgotten["id"] == a)
	nuked, err := c.Nuke(ctx, "DELETE ALL")
	ok(err)
	check("nuke empties the store", nuked["ok"] == true)
	if n, err := store.Count(ctx); err != nil || n != 0 {
		t.Errorf("after nuke the store holds %d memories (%v)", n, err)
	}

	// Every route of the manifest was called, each by the method Routes names.
	hit := map[string]bool{}
	for _, route := range m.HTTPRoutes {
		pattern := routePattern(route)
		for _, used := range rec.used {
			hit[route] = hit[route] || pattern.MatchString(used)
		}
		if !hit[route] {
			t.Errorf("the round trip never called %s", route)
		}
	}
}

func statusIs(err error, status int) bool {
	var refused *client.Error
	return errors.As(err, &refused) && refused.Status == status
}

// Port of upstream tests/test_client.py test_a_scope_is_kept_apart, and of
// what follows from it on the other routes a client reads through.
func TestClientAScopeIsKeptApart(t *testing.T) {
	c, _, ts := liveClient(t, clientToken)
	ctx := context.Background()
	as := func(opts ...client.Option) *client.Client {
		t.Helper()
		scoped, err := client.New(ts.URL, append([]client.Option{client.WithToken(clientToken)}, opts...)...)
		if err != nil {
			t.Fatal(err)
		}
		return scoped
	}
	alice, bob := as(client.WithOwner("alice")), as(client.WithOwner("bob"))
	stored, err := alice.Remember(ctx, "alice's own note about the harbour", nil)
	if err != nil {
		t.Fatal(err)
	}
	mine := stored.ID
	if stored.OwnerID != "alice" {
		t.Errorf("the stored memory says owner_id %q, want alice", stored.OwnerID)
	}
	if got, err := alice.Get(ctx, mine); err != nil || got == nil {
		t.Errorf("alice cannot read her own note: %v, %v", got, err)
	}
	if got, err := bob.Get(ctx, mine); err != nil || got != nil {
		t.Errorf("bob read alice's note: %v, %v", got, err)
	}
	if listed, err := bob.ListRecent(ctx, nil); err != nil || len(listed.Memories) != 0 {
		t.Errorf("bob lists %v (%v), want nothing", listed, err)
	}
	if found, err := bob.Recall(ctx, "note about the harbour", nil); err != nil || len(found.Results) != 0 {
		t.Errorf("bob recalls %v (%v), want nothing", found, err)
	}
	if found, err := alice.Recall(ctx, "note about the harbour", nil); err != nil || len(found.Results) != 1 {
		t.Errorf("alice recalls %v (%v), want her note", found, err)
	}
	if stats, err := bob.Stats(ctx); err != nil || stats["count"] != 0.0 {
		t.Errorf("bob's stats = %v (%v), want count 0", stats, err)
	}
	// A narrower scope of the same owner sees its own rows only; the owner
	// sees them all; nobody in particular sees everything.
	work := as(client.WithOwner("alice"), client.WithSession("work"))
	if _, err := work.Remember(ctx, "a note made at work", nil); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]int{"work": 1, "alice": 2, "all": 2} {
		who := map[string]*client.Client{"work": work, "alice": alice, "all": c}[name]
		if listed, err := who.ListRecent(ctx, nil); err != nil || len(listed.Memories) != want {
			t.Errorf("%s lists %d memories (%v), want %d", name, len(listed.Memories), err, want)
		}
	}
	if _, err := bob.Forget(ctx, mine); !client.IsNotFound(err) {
		t.Errorf("bob forgetting alice's note: %v, want not found", err)
	}
	if got, _ := alice.Get(ctx, mine); got == nil {
		t.Error("alice's note did not survive bob's forget")
	}
}

// A full store answers 507 with code quota_exceeded and the counts, and the
// client hands all three on.
func TestClientAFullStoreSaysSo(t *testing.T) {
	c, _, _ := liveClientWith(t, "", func(cfg *memory.StoreConfig) { cfg.MaxMemories = 2 })
	ctx := context.Background()
	for _, text := range []string{"the first of two", "the second of two"} {
		if _, err := c.Remember(ctx, text, nil); err != nil {
			t.Fatal(err)
		}
	}
	_, err := c.Remember(ctx, "one more than fits", nil)
	var refused *client.Error
	if !errors.As(err, &refused) {
		t.Fatalf("err = %v, want *client.Error", err)
	}
	if refused.Status != 507 || refused.Code != "quota_exceeded" || !client.IsQuotaExceeded(err) {
		t.Errorf("status %d code %q, want 507 quota_exceeded", refused.Status, refused.Code)
	}
	if refused.Used == nil || refused.Max == nil || *refused.Used != 2 || *refused.Max != 2 {
		t.Errorf("used/max = %v/%v, want 2/2", refused.Used, refused.Max)
	}
	if !strings.Contains(refused.Message, "there is no room for 1 more") {
		t.Errorf("message = %q", refused.Message)
	}
	if _, err := c.RememberMany(ctx, []client.RememberItem{{Text: "a batch"}}, nil); !client.IsQuotaExceeded(err) {
		t.Errorf("remember_many into a full store: %v, want quota_exceeded", err)
	}
	if stats, err := c.Stats(ctx); err != nil || stats["count"] != 2.0 || stats["quota"].(map[string]any)["max"] != 2.0 {
		t.Errorf("stats = %v (%v), want count 2 under a quota of 2", stats, err)
	}
}

func TestClientARefusedValue(t *testing.T) {
	c, _, _ := liveClient(t, "")
	_, err := c.Recall(context.Background(), "x", &client.RecallOptions{Mode: "telepathy"})
	var refused *client.Error
	if !errors.As(err, &refused) {
		t.Fatalf("err = %v, want *client.Error", err)
	}
	if refused.Status != 400 || !strings.Contains(refused.Message, "mode") || !strings.Contains(err.Error(), "400") ||
		refused.Code != "" || !reflect.DeepEqual(refused.Body, map[string]any{"error": refused.Message}) {
		t.Errorf("a refused value: %+v", refused)
	}
	_, err = c.Remember(context.Background(), "", nil)
	if !errors.As(err, &refused) || refused.Status != 400 {
		t.Errorf("an empty text: %v", err)
	}
}

func TestClientAMissingOrWrongToken(t *testing.T) {
	c, _, ts := liveClient(t, clientToken)
	ctx := context.Background()
	if _, err := c.Stats(ctx); err != nil {
		t.Fatalf("with the token: %v", err)
	}
	for _, opts := range [][]client.Option{nil, {client.WithToken("wrong")}} {
		stranger, err := client.New(ts.URL, opts...)
		if err != nil {
			t.Fatal(err)
		}
		_, err = stranger.Stats(ctx)
		var refused *client.Error
		if !client.IsUnauthorized(err) || !errors.As(err, &refused) || refused.Message != "unauthorized" {
			t.Errorf("stats with %d options: %v, want a 401", len(opts), err)
		}
		// The probes need no token.
		if health, err := stranger.Health(ctx); err != nil || health.Status != "ok" {
			t.Errorf("health: %+v, %v", health, err)
		}
		if ready, err := stranger.Ready(ctx); err != nil || !ready.Ready {
			t.Errorf("ready: %+v, %v", ready, err)
		}
	}
}

func TestClientAReadOnlyServerSaysSoByCode(t *testing.T) {
	c, store, _ := liveClient(t, "")
	store.EnterReadOnly()
	ctx := context.Background()
	_, err := c.Remember(ctx, "x", nil)
	var refused *client.Error
	if !errors.As(err, &refused) || refused.Status != 403 || refused.Code != "read_only" ||
		refused.Hint == "" || !client.IsReadOnly(err) {
		t.Errorf("a write to a read-only server: %+v (%v)", refused, err)
	}
	if stats, err := c.Stats(ctx); err != nil || stats["total"] != 0.0 {
		t.Errorf("reading still works: %v, %v", stats, err)
	}
}

func TestClientWhatIsNotThere(t *testing.T) {
	c, _, _ := liveClient(t, clientToken)
	ctx := context.Background()
	for name, call := range map[string]func() error{
		"forget": func() error { _, err := c.Forget(ctx, "nobody"); return err },
		"edit": func() error {
			_, err := c.Edit(ctx, "nobody", &client.EditOptions{Pinned: client.Ptr(true)})
			return err
		},
		"history":     func() error { _, err := c.History(ctx, "nobody"); return err },
		"neighbors":   func() error { _, err := c.Neighbors(ctx, "nobody", nil); return err },
		"gap_resolve": func() error { _, err := c.GapResolve(ctx, "no-gap", "no-answer"); return err },
		"import": func() error {
			_, err := c.Import(ctx, filepath.Join(t.TempDir(), "absent.ahkai"), nil)
			return err
		},
	} {
		if err := call(); !client.IsNotFound(err) {
			t.Errorf("%s of what is not there: %v, want a 404", name, err)
		}
	}
	// An id is one segment of the path, whatever it holds.
	if mem, err := c.Get(ctx, "a/b ?c"); mem != nil || err != nil {
		t.Errorf("an id with a slash: %v, %v", mem, err)
	}
}

func TestClientArchivePaths(t *testing.T) {
	ctx := context.Background()
	c, _, _ := liveClient(t, clientToken)
	if _, err := c.Remember(ctx, "The archive holds this", &client.RememberOptions{Tags: []string{"keep"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Remember(ctx, "And not this one", nil); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "sub dir", "x.ahkai")
	out, err := c.Export(ctx, archive, &client.ExportOptions{Tags: []string{"keep"}, IncludeVectors: client.Ptr(false)})
	var refused *client.Error
	if errors.As(err, &refused) {
		// The directory is the caller's to make; the refusal is a 400, not a 500.
		if refused.Status != 400 {
			t.Fatalf("export into a missing directory: %v", err)
		}
		archive = filepath.Join(t.TempDir(), "x y.ahkai")
		out, err = c.Export(ctx, archive, &client.ExportOptions{Tags: []string{"keep"}, IncludeVectors: client.Ptr(false)})
	}
	if err != nil || out["count"] != 1.0 || out["path"] != archive {
		t.Fatalf("export = %v, %v; want the one tagged memory at %s", out, err, archive)
	}
	dry, err := c.Import(ctx, archive, &client.ImportOptions{DryRun: true})
	if err != nil || dry == nil {
		t.Errorf("a dry import: %v, %v", dry, err)
	}
	for _, blank := range []string{"", "   "} {
		if _, err := c.Export(ctx, blank, nil); !errors.As(err, &refused) || refused.Status != 400 {
			t.Errorf("export to %q: %v, want a 400", blank, err)
		}
	}

	// A server without a token does not touch its disk for a caller.
	open, _, _ := liveClient(t, "")
	if _, err := open.Export(ctx, archive, nil); !errors.As(err, &refused) || refused.Status != 403 ||
		!strings.Contains(refused.Message, "token") {
		t.Errorf("export on a tokenless server: %v, want a 403 naming the token", err)
	}
	if _, err := open.Import(ctx, archive, nil); !errors.As(err, &refused) || refused.Status != 403 {
		t.Errorf("import on a tokenless server: %v, want a 403", err)
	}
}

func TestClientFollowsTheChangeFeed(t *testing.T) {
	ctx := context.Background()
	c, _, _ := liveClient(t, "", client.WithTimeout(10*time.Second))
	start, err := c.Changes(ctx, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	// A waiting call returns as soon as something is written.
	done := make(chan *client.ChangePage, 1)
	go func() {
		page, err := c.Changes(ctx, start.Head, &client.ChangesOptions{Wait: 8, Include: "after"})
		if err != nil {
			t.Errorf("waiting for a change: %v", err)
		}
		done <- page
	}()
	time.Sleep(100 * time.Millisecond)
	began := time.Now()
	mem, err := c.Remember(ctx, "written while another call waits", nil)
	if err != nil {
		t.Fatal(err)
	}
	select {
	case page := <-done:
		if page == nil || len(page.Changes) != 1 || page.Changes[0].ID != mem.ID ||
			page.Changes[0].After["text"] != mem.Text || page.Next <= start.Head {
			t.Errorf("the page after the write: %+v", page)
		}
		if waited := time.Since(began); waited > 5*time.Second {
			t.Errorf("the waiting call took %v to see the write", waited)
		}
	case <-time.After(9 * time.Second):
		t.Fatal("the waiting call did not return")
	}
}
