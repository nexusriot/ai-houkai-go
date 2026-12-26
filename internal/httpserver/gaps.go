package httpserver

import (
	"errors"
	"net/http"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func init() {
	registerRoutes(func(s *Server, mux *http.ServeMux) {
		mux.HandleFunc("POST /gaps", s.wrap(s.gapOpen))
		mux.HandleFunc("GET /gaps", s.wrap(s.gapList))
		mux.HandleFunc("POST /gaps/{id}/resolve", s.wrap(s.gapResolve))
	})
}

// gapOpen records that something is not known: {question, tags?, importance?}.
func (s *Server) gapOpen(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	question, err := requireStr(b, "question")
	if err != nil {
		return 0, nil, err
	}
	gap, isNew, err := s.store.GapOpen(r.Context(), question, bodyStrSlice(b, "tags"), bodyFloatPtr(b, "importance"))
	if err != nil {
		return 0, nil, err
	}
	out := memory.GapReport(gap)
	out["new"] = isNew
	if isNew {
		return 201, out, nil
	}
	return 200, out, nil
}

// gapList lists what is known not to be held: ?status=open|resolved|all&limit=.
func (s *Server) gapList(r *http.Request) (int, any, error) {
	gaps, err := s.store.GapList(r.Context(), qsStr(r, "status", "open"), qsInt(r, "limit", 50))
	if err != nil {
		return 0, nil, err
	}
	state, err := s.store.GapStatus(r.Context())
	if err != nil {
		return 0, nil, err
	}
	reports := make([]map[string]any, len(gaps))
	for i, g := range gaps {
		reports[i] = memory.GapReport(g)
	}
	return 200, map[string]any{
		"gaps": reports, "open": state.Open, "resolved": state.Resolved,
		"auto_resolve": state.AutoResolve, "threshold": state.Threshold,
		"auto_open": state.AutoOpen, "miss": state.Miss, "auto_opened": state.AutoOpened,
	}, nil
}

// gapResolve closes a gap with the memory that answers it: {answer_id}.
func (s *Server) gapResolve(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	answer, err := requireStr(b, "answer_id")
	if err != nil {
		return 0, nil, err
	}
	gap, err := s.store.GapResolve(r.Context(), r.PathValue("id"), answer)
	if errors.Is(err, memory.ErrNotFound) {
		return 0, nil, errStatus(404, "%s", err.Error())
	}
	if err != nil {
		return 0, nil, err
	}
	return 200, memory.GapReport(gap), nil
}
