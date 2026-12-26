// The change feed: what happened to a collection after a journal number.
package memory

import "strings"

// Change kinds: what a consumer does about a change.
const (
	ChangeUpsert = "upsert" // fetch the memory again
	ChangeDelete = "delete" // drop it
	ChangeLink   = "link"   // its edges changed
	ChangeSignal = "signal" // informational
	ChangeReset  = "reset"  // list everything again
)

// ChangeIncludes are the values Changes accepts for include.
var ChangeIncludes = []string{"ids", "after", "full"}

// changeKinds maps a journal op to its kind. Ops with their own row in the
// journal only because they are worth auditing map to "" and are not
// reported.
var changeKinds = map[string]string{
	"remember": ChangeUpsert, "import": ChangeUpsert, "edit": ChangeUpsert,
	"restore": ChangeUpsert, "supersede": ChangeUpsert,
	"forget": ChangeDelete,
	"link":   ChangeLink, "unlink": ChangeLink,
	"feedback": ChangeSignal,
	"nuke":     ChangeReset, "rebuild_vectors": ChangeReset, "restore_backup": ChangeReset,
	"export": "", "backup": "",
	// A compaction's stand-in for older entries, and what took its number
	// before: whoever was reading there has to start over.
	"snapshot": ChangeReset, "compact": "",
	// An erasure removes rows without saying which; the lines it blanked say
	// nothing at all.
	"erase": ChangeReset, "erased": "",
}

// changeKind is the kind of one entry, "" when it is not reported.
func changeKind(e JournalEntry) string {
	if e.Op == "undo" {
		switch of, _ := e.Meta["of_op"].(string); of {
		case "remember":
			return ChangeDelete
		case "link", "unlink":
			return ChangeLink
		case "feedback":
			return ChangeSignal
		}
		return ChangeUpsert
	}
	kind, known := changeKinds[e.Op]
	if !known {
		// An op this version does not know may have done anything.
		return ChangeReset
	}
	return kind
}

// Change is one change to the store, as Changes reports it. The states are
// left out unless they were asked for.
type Change struct {
	Seq    int64          `json:"seq"`
	TS     float64        `json:"ts"`
	Kind   string         `json:"kind"`
	Op     string         `json:"op"`
	Actor  string         `json:"actor"`
	ID     string         `json:"id"`
	Meta   map[string]any `json:"meta"`
	After  map[string]any `json:"after,omitempty"`
	Before map[string]any `json:"before,omitempty"`
}

// ChangePage is one answer of the change feed.
type ChangePage struct {
	Changes []Change `json:"changes"`
	Next    int64    `json:"next"`  // pass as since on the next call
	Head    int64    `json:"head"`  // the journal's head when the page was cut
	Reset   bool     `json:"reset"` // list everything again: this page cannot bring a copy up to date
}

// Changes reports what happened to this collection after journal number
// since. Call it again with the page's Next to follow the store. A page
// carries ids only unless include asks for the state after each change
// ("after") or on both sides ("full"); "" means "ids".
//
// Reset on the page: list the memories first, then apply its changes and
// carry on from Next. That is the answer to a reset among the changes, and
// when the entries after since are no longer all on disk (or never were). A
// store that does not journal gives it every time.
func (s *MemoryStore) Changes(since int64, limit int, include string) (ChangePage, error) {
	if include == "" {
		include = "ids"
	}
	if include != "ids" && include != "after" && include != "full" {
		return ChangePage{}, validationErrorf("include must be one of %s", strings.Join(ChangeIncludes, ", "))
	}
	if limit < 1 {
		return ChangePage{}, validationErrorf("limit must be at least 1")
	}
	if since < 0 {
		return ChangePage{}, validationErrorf("since must not be negative")
	}
	if s.journal == nil {
		return ChangePage{Changes: []Change{}, Reset: true}, nil
	}
	// Read first: what is written while the page is being cut is next time's.
	head := s.journal.Head()
	if s.changesLost(since, head) {
		return ChangePage{Changes: []Change{}, Next: head, Head: head, Reset: true}, nil
	}
	changes := []Change{}
	lastReset := -1
	s.journal.readFrom(since, true, func(e JournalEntry) bool {
		if e.Seq > head {
			return false
		}
		kind := changeKind(e)
		if kind == "" {
			return true
		}
		c := Change{Seq: e.Seq, TS: e.TS, Kind: kind, Op: e.Op, Actor: e.Actor, ID: e.ID, Meta: e.Meta}
		if include != "ids" {
			c.After = e.After
		}
		if include == "full" {
			c.Before = e.Before
		}
		if kind == ChangeReset {
			lastReset = len(changes)
		}
		changes = append(changes, c)
		return len(changes) < limit
	})
	next := head
	if len(changes) == limit {
		next = changes[len(changes)-1].Seq
	}
	// What led up to a reset is moot, and applied on top of a fresh listing
	// it would bring back rows that are gone.
	if lastReset >= 0 {
		changes = changes[lastReset:]
	}
	return ChangePage{Changes: changes, Next: next, Head: head, Reset: lastReset >= 0}, nil
}

// changesLost says whether entries after since are missing from the journal.
func (s *MemoryStore) changesLost(since, head int64) bool {
	if since > head {
		return true // a number from another journal, or from before it was removed
	}
	if since == head {
		return false
	}
	if since == 0 && s.journal.HasUnnumberedStart() {
		return true
	}
	return since < s.journal.Oldest()-1
}

// undoneEdgeMeta is the meta of the undo of a link or unlink: it names the
// edge, so whoever follows the feed knows whose edges changed.
func undoneEdgeMeta(e JournalEntry) map[string]any {
	meta := map[string]any{"of": e.TS, "of_op": e.Op}
	for _, key := range []string{"src_id", "dst_id", "rel"} {
		if v, ok := e.Meta[key]; ok {
			meta[key] = v
		}
	}
	return meta
}
