package httpserver

import (
	"net/http"
	"strconv"
)

func init() {
	registerRoutes(func(s *Server, mux *http.ServeMux) {
		mux.HandleFunc("GET /privacy/scan", s.wrap(s.privacyScan))
	})
}

// privacyScan says which memories hold personal data: ids and kinds, never a
// value. A limit that is no number counts as the default, one below zero as
// zero, as in the Python port.
func (s *Server) privacyScan(r *http.Request) (int, any, error) {
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil {
		limit = 50
	}
	report, err := s.store.PIIScan(r.Context(), max(limit, 0), nil)
	if err != nil {
		return 0, nil, err
	}
	return 200, report, nil
}
