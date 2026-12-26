package httpserver

import (
	"errors"
	"net/http"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func init() {
	registerRoutes(func(s *Server, mux *http.ServeMux) {
		mux.HandleFunc("POST /journal/compact", s.wrap(s.journalCompact))
	})
}

// journalCompact folds the journal's older part: {keep_days?, before?}.
func (s *Server) journalCompact(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	before, err := parseTimeVal(b["before"])
	if err != nil {
		return 0, nil, err
	}
	summary, err := s.store.CompactJournal(r.Context(), memory.CompactOpts{
		KeepDays: bodyF64Ptr(b, "keep_days"), Before: before})
	if errors.Is(err, memory.ErrReadOnly) {
		return 0, nil, errStatus(409, "%s", err.Error())
	}
	if err != nil {
		return 0, nil, err // validation → 400 via wrap
	}
	return 200, summary, nil
}
