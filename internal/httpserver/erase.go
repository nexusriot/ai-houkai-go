package httpserver

import (
	"errors"
	"net/http"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func init() {
	registerRoutes(func(s *Server, mux *http.ServeMux) {
		mux.HandleFunc("POST /erase", s.wrap(s.erase))
	})
}

// erase removes one scope from every file the store keeps:
// {owner_id?, agent_id?, session_id?, apply?, confirm?, verify?}. Counts only
// unless apply; applying needs the confirm string, like /nuke. A server or a
// request bound to a scope is refused.
func (s *Server) erase(r *http.Request) (int, any, error) {
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	scope := memory.Scope{
		OwnerID:   bodyStr(b, memory.ScopeFields[0], ""),
		AgentID:   bodyStr(b, memory.ScopeFields[1], ""),
		SessionID: bodyStr(b, memory.ScopeFields[2], ""),
	}
	apply := bodyBool(b, "apply")
	if apply && bodyStr(b, "confirm", "") != memory.EraseConfirm {
		return 0, nil, errStatus(400, `refusing to erase: pass {"confirm": "ERASE"}`)
	}
	receipt, err := s.store.EraseScope(r.Context(), scope, memory.EraseOpts{
		Apply: apply, NoVerify: !bodyBoolDef(b, "verify", true)})
	if errors.Is(err, memory.ErrReadOnly) {
		return 0, nil, errStatus(409, "%s", err.Error())
	}
	if err != nil {
		return 0, nil, err // a missing or unusable scope → 400 via wrap; busy → 503
	}
	return 200, receipt, nil
}
