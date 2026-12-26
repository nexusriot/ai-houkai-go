package httpserver

import (
	"net/http"
	"strings"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

// A request names its scope in these headers; see memory.Scope.
const (
	HeaderOwner   = "X-Houkai-Owner"
	HeaderAgent   = "X-Houkai-Agent"
	HeaderSession = "X-Houkai-Session"
)

// requestScope is the scope a request asks for.
func requestScope(r *http.Request) memory.Scope {
	return memory.Scope{
		OwnerID:   strings.TrimSpace(r.Header.Get(HeaderOwner)),
		AgentID:   strings.TrimSpace(r.Header.Get(HeaderAgent)),
		SessionID: strings.TrimSpace(r.Header.Get(HeaderSession)),
	}
}

// enterScope makes the store of this request the server's own within the
// scope the request names: narrower than the one the server was started in,
// or the request is refused (400). The caller holds storeMu; leave puts the
// server's store back.
//
// A scope partitions; it does not authenticate. Anyone who can reach the API
// with the token can name any owner.
func (s *Server) enterScope(r *http.Request) (leave func(), err error) {
	view, err := s.whole.Scoped(requestScope(r))
	if err != nil {
		return nil, err
	}
	s.store = view
	return func() { s.store = s.whole }, nil
}
