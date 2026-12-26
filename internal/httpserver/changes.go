package httpserver

import (
	"math"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

const (
	changesMaxLimit = 5000
	waitMaxSeconds  = 25.0
	waitMaxClients  = 16
)

// waitPoll is how often a waiting request looks at the journal file.
var waitPoll = 250 * time.Millisecond

// waiters holds one slot per client waiting on GET /changes?wait=. A waiting
// request costs a goroutine and a poll, so their number is bounded.
var waiters = make(chan struct{}, waitMaxClients)

func init() {
	registerRoutes(func(s *Server, mux *http.ServeMux) {
		mux.HandleFunc("GET /changes", s.awaitChange(s.wrap(s.changes)))
	})
}

// awaitChange is the waiting half of GET /changes?wait=. It runs before the
// request takes the store lock: a wait inside it would hold up every other
// request, the write that ends the wait included, for as long as it lasts.
func (s *Server) awaitChange(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		wait, _ := strconv.ParseFloat(q.Get("wait"), 64)
		since, err := strconv.ParseInt(q.Get("since"), 10, 64)
		if q.Get("since") == "" {
			since, err = 0, nil
		}
		// A since that does not parse is refused by the route itself.
		if wait > 0 && !math.IsInf(wait, 0) && err == nil {
			select {
			case waiters <- struct{}{}:
			default:
				w.Header().Set("Retry-After", "1")
				writeJSON(w, 429, map[string]any{"error": "too many waiting clients"})
				return
			}
			waitForChange(r, s.whole.Journal(), since, wait)
			<-waiters
		}
		next(w, r)
	}
}

// waitForChange returns once the journal has moved past since, after seconds
// (25 at most), or when the client has gone. It looks at the journal file
// only and holds neither the store nor its lock, so waiting clients cost the
// others nothing.
func waitForChange(r *http.Request, j *memory.Journal, since int64, seconds float64) {
	if j == nil {
		return
	}
	deadline := time.Now().Add(time.Duration(math.Min(seconds, waitMaxSeconds) * float64(time.Second)))
	var seen os.FileInfo
	first := true
	for {
		now, _ := os.Stat(j.Path)
		changed := first || (now == nil) != (seen == nil) ||
			(now != nil && (!os.SameFile(now, seen) || now.Size() != seen.Size()))
		if changed {
			first, seen = false, now
			if j.Head() != since {
				return
			}
		}
		left := time.Until(deadline)
		if left <= 0 {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(min(waitPoll, left)):
		}
	}
}

func (s *Server) changes(r *http.Request) (int, any, error) {
	since, err := strconv.ParseInt(r.URL.Query().Get("since"), 10, 64)
	if raw := r.URL.Query().Get("since"); raw == "" {
		since = 0
	} else if err != nil {
		return 0, nil, errStatus(400, "'%s' is not a valid integer", raw)
	}
	page, err := s.store.Changes(since, min(qsInt(r, "limit", 500), changesMaxLimit),
		r.URL.Query().Get("include"))
	if err != nil {
		return 0, nil, err
	}
	return 200, page, nil
}

// bodySeq reads the journal number of a request body; given is false when
// there is none.
func bodySeq(b map[string]any) (seq int64, given bool) {
	switch v := b["seq"].(type) {
	case nil:
		return 0, false
	case float64:
		if v == math.Trunc(v) {
			return int64(v), true
		}
	}
	panic(errStatus(400, "'seq' must be an integer"))
}
