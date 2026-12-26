package memory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/nexusriot/ai-houkai-go/internal/sidecar"
	"github.com/nexusriot/ai-houkai-go/internal/vector"
)

// Feedback nobody gave: what an agent did with what it recalled.
//
// Experimental, and off by default. A store opened with ImplicitFeedback turns
// what an agent does after a recall into weak feedback (see feedback.go),
// without the agent saying anything:
//
//   - it opened one of the results (asked for it by id): a quarter of a
//     "helpful";
//   - it linked one of them to something: half a "helpful";
//   - it stored something that builds on one of them (an echo: the new text is
//     close to the result's): a quarter of a "helpful";
//   - it superseded or forgot one of them: half an "unhelpful", said before
//     the memory goes, so the copy that can come back carries it;
//   - it asked again in other words within two minutes: a tenth of an
//     "unhelpful" for the results it had not used and did not get again.
//
// Each is journaled as feedback marked with where it came from (via), so it
// fades, is capped, shows in the history and can be undone like any other, and
// so `houkai eval signals` can hold it against what people said outright.
//
// The store keeps the last recalls to know what a later call refers to: in
// memory for a server, and for a process that ends with every command (the
// CLI, KeepRecallsOnDisk) in a file beside the store. That file holds ids,
// times and hashes of the words asked, never a question, and nothing older
// than ten minutes. The store is told of recalls and uses by the surfaces
// (NoteRecall, NoteUse, NoteWrite): its own methods are also called from
// inside, where a read is not a choice an agent made.

const (
	// ImplicitActor is who the journal says gave feedback drawn from use.
	ImplicitActor = "implicit"
	// EchoSimilarity is how close a new memory is to a result it builds on;
	// not measured.
	EchoSimilarity = 0.6

	implicitWindow  = 600.0 // seconds after a recall that a use still refers to it
	implicitReask   = 120.0
	implicitOverlap = 0.5 // shared words over all words, for "the same question again"
	implicitTop     = 5   // results of a recall an agent can be taken to have read
	implicitPackTop = 20  // of a pack: it was all put before the agent
	implicitKeep    = 64  // recalls remembered
)

// ImplicitSignal is what a way of using a result says, and how much of one
// signal it is.
type ImplicitSignal struct {
	Signal FeedbackSignal
	Weight float64
}

// ImplicitSignals is every way a signal is drawn.
var ImplicitSignals = map[string]ImplicitSignal{
	"opened":     {FeedbackHelpful, 0.25},
	"linked":     {FeedbackHelpful, 0.5},
	"echoed":     {FeedbackHelpful, 0.25},
	"superseded": {FeedbackUnhelpful, 0.5},
	"forgotten":  {FeedbackUnhelpful, 0.5},
	"reasked":    {FeedbackUnhelpful, 0.1},
}

// ImplicitUses are the uses a surface can report with NoteUse.
var ImplicitUses = []string{"forgotten", "linked", "opened", "superseded"}

// implicitNow is the clock of what was shown when; a test moves it.
var implicitNow = nowFloat

func hashed(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:])[:16]
}

// shownRecall is one recall an agent was shown the results of.
type shownRecall struct {
	At      float64  `json:"at"`
	Words   []string `json:"words"` // hashes of the words asked, sorted
	IDs     []string `json:"ids"`
	Scope   string   `json:"scope"` // a hash of the scope it was asked in
	Used    []string `json:"used"`
	Reasked bool     `json:"reasked"`
	query   string   // "" for one read back from the file: it is not kept there
}

// recallFromFile reads one entry of the file, or reports that it is not one.
func recallFromFile(raw any) (shownRecall, bool) {
	entry, _ := raw.(map[string]any)
	at, okAt := entry["at"].(float64)
	scope, okScope := entry["scope"].(string)
	reasked, okReasked := entry["reasked"].(bool)
	words, okWords := stringList(entry["words"])
	ids, okIDs := stringList(entry["ids"])
	used, okUsed := stringList(entry["used"])
	if !(okAt && okScope && okReasked && okWords && okIDs && okUsed) {
		return shownRecall{}, false
	}
	return shownRecall{At: at, Words: words, IDs: ids, Scope: scope, Used: used, Reasked: reasked}, true
}

func stringList(raw any) ([]string, bool) {
	items, ok := raw.([]any)
	out := make([]string, 0, len(items))
	for _, v := range items {
		s, isText := v.(string)
		if !isText {
			return nil, false
		}
		out = append(out, s)
	}
	return out, ok
}

// implicitState is what the store knows of the last recalls.
type implicitState struct {
	mu      sync.Mutex
	recalls []shownRecall
	counts  map[string]int
	signals sync.Mutex // one signal at a time: each borrows the store's actor
}

// RecallsPath is the sidecar of the last recalls shown, kept for a process
// that ends with every command.
func RecallsPath(storePath, collection string) string {
	return filepath.Join(sidecar.StoreParent(storePath),
		"recalls."+sidecar.StoreKey(storePath, collection)+".json")
}

func (s *MemoryStore) recallsFile() string {
	if s.cfg.ImplicitFeedback && s.cfg.KeepRecallsOnDisk {
		return RecallsPath(s.cfg.Path, s.cfg.Collection)
	}
	return ""
}

func writeRecalls(path string, recalls []shownRecall) error {
	if recalls == nil {
		recalls = []shownRecall{}
	}
	return sidecar.WriteJSON(path, map[string]any{"recalls": recalls})
}

// withRecalls hands fn the last recalls, to read and change. With a file, it
// is read and written under its lock, and what is too old to matter is left
// out.
func (s *MemoryStore) withRecalls(fn func(recalls *[]shownRecall)) {
	st := &s.implicit
	st.mu.Lock()
	defer st.mu.Unlock()
	trim := func() {
		if over := len(st.recalls) - implicitKeep; over > 0 {
			st.recalls = slices.Delete(st.recalls, 0, over)
		}
	}
	path := s.recallsFile()
	if path == "" {
		fn(&st.recalls)
		trim()
		return
	}
	release, err := sidecar.Lock(path + ".lock")
	if err != nil {
		log.Printf("ai-houkai: implicit: %v", err)
		fn(&st.recalls)
		trim()
		return
	}
	defer release()
	horizon := implicitNow() - implicitWindow
	raw, err := sidecar.ReadJSON(path) // a damaged file is set aside and started again
	if err != nil {
		log.Printf("ai-houkai: implicit: %v", err)
	}
	st.recalls = nil
	entries, _ := raw["recalls"].([]any)
	for _, entry := range entries {
		if r, ok := recallFromFile(entry); ok && r.At >= horizon {
			st.recalls = append(st.recalls, r)
		}
	}
	trim()
	fn(&st.recalls)
	trim()
	if _, statErr := os.Stat(path); !s.readOnly.Load() && (len(st.recalls) > 0 || statErr == nil) {
		if err := writeRecalls(path, st.recalls); err != nil {
			log.Printf("ai-houkai: implicit: %v", err)
		}
	}
}

func (s *MemoryStore) scopeHash() string { return hashed(s.cfg.Scope.String()) }

// NoteRecall tells the store that an agent was shown ids, best first, for
// query: a recall, or a pack (which an agent reads more of). narrowed says the
// search was limited by a filter, so that finding little is no sign of a gap.
// It does nothing unless the store learns from use or opens gaps by itself.
func (s *MemoryStore) NoteRecall(ctx context.Context, query string, ids []string, pack, narrowed bool) {
	if s.readOnly.Load() {
		return
	}
	ids = uniqueStrings(ids)
	if !narrowed {
		s.gapMissed(ctx, query, ids[:min(len(ids), implicitTop)])
	}
	if !s.cfg.ImplicitFeedback {
		return
	}
	top := implicitTop
	if pack {
		top = implicitPackTop
	}
	ids = ids[:min(len(ids), top)]
	now, scope := implicitNow(), s.scopeHash()
	words := []string{}
	for _, w := range tokenize(query) {
		words = append(words, hashed(w))
	}
	slices.Sort(words)
	words = slices.Compact(words)

	type passedOver struct {
		query string
		ids   []string
	}
	var passed []passedOver
	s.withRecalls(func(recalls *[]shownRecall) {
		for i := range *recalls {
			r := &(*recalls)[i]
			if r.Reasked || r.Scope != scope || now-r.At > implicitReask || len(words) == 0 ||
				len(r.Words) == 0 || slices.Equal(r.Words, words) || overlap(r.Words, words) < implicitOverlap {
				continue
			}
			r.Reasked = true
			var left []string
			for _, id := range r.IDs {
				if !slices.Contains(r.Used, id) && !slices.Contains(ids, id) {
					left = append(left, id)
				}
			}
			passed = append(passed, passedOver{r.query, left})
		}
		*recalls = append(*recalls, shownRecall{At: now, query: query, Words: words, IDs: ids, Scope: scope, Used: []string{}})
	})
	for _, p := range passed {
		s.implicitSignal(ctx, p.ids, p.query, "reasked")
	}
}

// overlap is the shared words over all words of two sorted sets.
func overlap(a, b []string) float64 {
	shared := 0
	for _, w := range a {
		if _, found := slices.BinarySearch(b, w); found {
			shared++
		}
	}
	return float64(shared) / float64(len(a)+len(b)-shared)
}

// NoteRecalled is NoteRecall for the results of Recall with opts. A read that
// leaves no trace is not an agent at work.
func (s *MemoryStore) NoteRecalled(ctx context.Context, query string, hits []MemoryWithScore, opts RecallOpts) {
	if opts.NoTouch {
		return
	}
	ids := make([]string, len(hits))
	for i, h := range hits {
		ids[i] = h.ID
	}
	s.NoteRecall(ctx, query, ids, false, Narrowed(opts))
}

// NotePacked is NoteRecall for the result of RecallPack with opts.
func (s *MemoryStore) NotePacked(ctx context.Context, query string, pack PackResult, opts PackOpts) {
	if opts.NoTouch {
		return
	}
	s.NoteRecall(ctx, query, pack.IDs(), true, Narrowed(RecallOpts{
		Type: opts.Type, Tag: opts.Tag, MinImportance: opts.MinImportance, Source: opts.Source,
		Since: opts.Since, Until: opts.Until, Entity: opts.Entity, AsOf: opts.AsOf,
		ExcludeTags: opts.ExcludeTags, IncludeSuperseded: opts.IncludeSuperseded}))
}

// NotePackedTask is NoteRecall for the result of AutoContextPack. A task is
// not a question: what it lacks is no gap.
func (s *MemoryStore) NotePackedTask(ctx context.Context, task string, pack PackResult, touch bool) {
	if touch {
		s.NoteRecall(ctx, task, pack.IDs(), true, true)
	}
}

// NoteUse tells the store what an agent did with memories: it "opened" or
// "linked" them, or is about to have them "superseded" or "forgotten" (say so
// before a memory goes, while it is there). Those a recall of the last ten
// minutes showed it are credited, once per recall; it returns how many were.
// It does nothing unless the store learns from use.
func (s *MemoryStore) NoteUse(ctx context.Context, ids []string, how string) (int, error) {
	if !slices.Contains(ImplicitUses, how) {
		return 0, validationErrorf("how must be one of ['%s'], got '%s'", strings.Join(ImplicitUses, "', '"), how)
	}
	if !s.cfg.ImplicitFeedback || s.readOnly.Load() {
		return 0, nil
	}
	full := make([]string, len(ids))
	for i, id := range ids {
		full[i] = s.fullID(ctx, id) // a surface may have been given a prefix
	}
	return s.implicitCredit(ctx, full, how), nil
}

// NoteWrite tells the store that an agent stored ids. A result of a recall of
// the last ten minutes that one of them builds on (its text is within
// EchoSimilarity) is credited as "echoed"; it returns how many were. It embeds
// nothing, and does nothing unless the store learns from use.
func (s *MemoryStore) NoteWrite(ctx context.Context, ids []string) int {
	if !s.cfg.ImplicitFeedback || s.readOnly.Load() {
		return 0
	}
	fresh := uniqueStrings(ids)
	now, scope := implicitNow(), s.scopeHash()
	var shown []string
	s.withRecalls(func(recalls *[]shownRecall) {
		for _, r := range *recalls {
			if r.Scope != scope || now-r.At > implicitWindow {
				continue
			}
			for _, id := range r.IDs {
				if !slices.Contains(r.Used, id) && !slices.Contains(fresh, id) && !slices.Contains(shown, id) {
					shown = append(shown, id)
				}
			}
		}
	})
	if len(fresh) == 0 || len(shown) == 0 {
		return 0
	}
	vectors, err := s.storedVectors(ctx, append(slices.Clone(fresh), shown...))
	if err != nil { // the write it follows has happened
		log.Printf("ai-houkai: could not look for what the new memories build on: %v", err)
		return 0
	}
	sort.Strings(shown)
	var builtOn []string
	for _, id := range shown {
		theirs, ok := vectors[id]
		if !ok {
			continue
		}
		for _, mine := range fresh {
			if v, ok := vectors[mine]; ok && float64(vector.CosineSim(theirs, v)) >= EchoSimilarity {
				builtOn = append(builtOn, id)
				break
			}
		}
	}
	return s.implicitCredit(ctx, builtOn, "echoed")
}

// NoteWritten is NoteWrite for the rows of a batch that were created by it:
// those not older than since.
func (s *MemoryStore) NoteWritten(ctx context.Context, mems []Memory, since float64) int {
	if !s.cfg.ImplicitFeedback {
		return 0
	}
	var created []string
	for _, m := range mems {
		if m.CreatedAt >= since {
			created = append(created, m.ID)
		}
	}
	return s.NoteWrite(ctx, created)
}

func (s *MemoryStore) implicitCredit(ctx context.Context, ids []string, how string) int {
	now, scope := implicitNow(), s.scopeHash()
	type credit struct{ id, query string }
	var credited []credit
	s.withRecalls(func(recalls *[]shownRecall) {
		for _, id := range uniqueStrings(ids) {
			for i := len(*recalls) - 1; i >= 0; i-- {
				shown := &(*recalls)[i]
				if shown.Scope != scope || now-shown.At > implicitWindow || !slices.Contains(shown.IDs, id) {
					continue
				}
				if !slices.Contains(shown.Used, id) {
					shown.Used = append(shown.Used, id)
					sort.Strings(shown.Used)
					credited = append(credited, credit{id, shown.query})
				}
				break
			}
		}
	})
	for _, c := range credited {
		s.implicitSignal(ctx, []string{c.id}, c.query, how)
	}
	return len(credited)
}

// implicitSignal gives the feedback one use comes to. The call it follows has
// been answered, so a failure is logged and goes no further.
func (s *MemoryStore) implicitSignal(ctx context.Context, ids []string, query, how string) {
	if len(ids) == 0 {
		return
	}
	drawn := ImplicitSignals[how]
	st := &s.implicit
	st.signals.Lock()
	defer st.signals.Unlock()
	restore := s.AsActor(ImplicitActor)
	rated, err := s.Feedback(context.WithoutCancel(ctx), ids, drawn.Signal,
		FeedbackOpts{Weight: &drawn.Weight, Query: query, Via: "implicit:" + how})
	restore()
	if err != nil {
		log.Printf("ai-houkai: implicit: %v", err)
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.counts == nil {
		st.counts = map[string]int{}
	}
	st.counts[how] += len(rated)
}

// implicitDrop forgets that these memories were ever shown: they are being
// erased, and what was shown is a record of them.
func (s *MemoryStore) implicitDrop(ids []string) {
	gone := func(r shownRecall) bool {
		return slices.ContainsFunc(r.IDs, func(id string) bool { return slices.Contains(ids, id) })
	}
	if s.recallsFile() == "" {
		// Erased by a process that keeps no file; one may still be there.
		path := RecallsPath(s.cfg.Path, s.cfg.Collection)
		if _, err := os.Stat(path); err == nil {
			if release, err := sidecar.Lock(path + ".lock"); err == nil {
				raw, _ := sidecar.ReadJSON(path)
				entries, _ := raw["recalls"].([]any)
				var kept []shownRecall
				for _, entry := range entries {
					if r, ok := recallFromFile(entry); ok && !gone(r) {
						kept = append(kept, r)
					}
				}
				if err := writeRecalls(path, kept); err != nil {
					log.Printf("ai-houkai: implicit: %v", err)
				}
				release()
			}
		}
	}
	s.withRecalls(func(recalls *[]shownRecall) {
		*recalls = slices.DeleteFunc(*recalls, gone)
	})
}

// ImplicitStatus is whether the store learns from use, and what this process
// has drawn from it since it started.
type ImplicitStatus struct {
	Enabled bool           `json:"enabled"`
	Recalls int            `json:"recalls"`
	Signals map[string]int `json:"signals"`
}

// ImplicitStatus reports whether the store learns from use, how many recalls
// it knows of, and the signals this process has drawn.
func (s *MemoryStore) ImplicitStatus() ImplicitStatus {
	st := ImplicitStatus{Enabled: s.cfg.ImplicitFeedback, Signals: map[string]int{}}
	s.withRecalls(func(recalls *[]shownRecall) { st.Recalls = len(*recalls) })
	s.implicit.mu.Lock()
	defer s.implicit.mu.Unlock()
	for how := range ImplicitSignals {
		st.Signals[how] = s.implicit.counts[how]
	}
	return st
}

func uniqueStrings(items []string) []string {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, it := range items {
		if !seen[it] {
			seen[it] = true
			out = append(out, it)
		}
	}
	return out
}
