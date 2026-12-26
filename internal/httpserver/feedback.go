package httpserver

import (
	"net/http"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func init() {
	registerRoutes(func(s *Server, mux *http.ServeMux) {
		mux.HandleFunc("POST /feedback", s.wrap(s.feedback))
	})
}

// feedback says whether recalled memories helped: {ids, signal, weight?, query?}.
func (s *Server) feedback(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	// Not bodyStrSlice: a lone string here is a mistake, not a list of one.
	raw, isList := b["ids"].([]any)
	ids := make([]string, len(raw))
	for i, v := range raw {
		id, ok := v.(string)
		isList, ids[i] = isList && ok, id
	}
	if !isList {
		return 0, nil, errStatus(400, "ids must be a list of strings")
	}
	signal, err := requireStr(b, "signal")
	if err != nil {
		return 0, nil, err
	}
	rated, err := s.store.Feedback(r.Context(), ids, memory.FeedbackSignal(signal),
		memory.FeedbackOpts{Weight: bodyF64Ptr(b, "weight"), Query: optStr(b, "query")})
	if err != nil {
		return 0, nil, err // validation → 400 via wrap
	}
	return 200, memory.FeedbackReport(ids, rated, memory.FeedbackSignal(signal)), nil
}
