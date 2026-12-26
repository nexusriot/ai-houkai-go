package httpserver

import (
	"errors"
	"net/http"

	"github.com/nexusriot/ai-houkai-go/internal/memory"
)

func init() {
	registerRoutes(func(s *Server, mux *http.ServeMux) {
		mux.HandleFunc("POST /backup", s.wrap(s.backup))
	})
}

// backup backs up the whole store to a server-side path: {path?, tar?}. Like
// /export it requires a configured auth token (see archiveRouteAllowed).
// There is no route to restore one: that needs this very server to be
// stopped.
func (s *Server) backup(r *http.Request) (int, any, error) {
	if err := s.archiveRouteAllowed(r); err != nil {
		return 0, nil, err
	}
	b, err := readBody(r)
	if err != nil {
		return 0, nil, err
	}
	path := memory.DefaultBackupDir
	if v, given := b["path"]; given && v != nil && v != "" {
		if _, ok := v.(string); !ok {
			return 0, nil, errStatus(400, "path must be a string")
		}
		if path, err = diskPath(b); err != nil {
			return 0, nil, err
		}
	}
	summary, err := s.store.Backup(r.Context(), path, memory.BackupOpts{Tar: bodyBool(b, "tar")})
	switch {
	case errors.Is(err, memory.ErrStoreBusy):
		return 0, nil, err // 503, code "busy", via wrap
	case errors.Is(err, memory.ErrBackup), errors.Is(err, memory.ErrScope):
		return 0, nil, errStatus(400, "%s", err.Error())
	case err != nil:
		return 0, nil, diskError("backup", path, err)
	}
	return 200, summary, nil
}
