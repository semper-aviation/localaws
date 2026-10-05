package server

import (
	"context"
	"net/http"
	"os"
	"time"

	"github.com/semper-aviation/localaws/internal/webhooks"
)

// events serves /_localaws/api/events: GET lists each configured provider's
// actions with their forms, POST /send runs one.
func (s *Server) events(w http.ResponseWriter, r *http.Request, path string) {
	switch {
	case (path == "" || path == "/") && r.Method == http.MethodGet:
		writeJSON(w, http.StatusOK, s.Webhooks.Catalog())
	case path == "/send" && r.Method == http.MethodPost:
		var req webhooks.ActRequest
		if err := decode(r, &req); err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 15*time.Minute)
		defer cancel()
		res, err := s.Webhooks.Act(ctx, req)
		if err != nil {
			writeErr(w, http.StatusBadRequest, err)
			return
		}
		writeJSON(w, http.StatusOK, res)
	default:
		writeErr(w, http.StatusNotFound, errNotFound)
	}
}

// appEnv is a variable as the app sees it: the env files, else the shell.
func (s *Server) appEnv(key string) string {
	if v, ok := s.FileEnv[key]; ok {
		return v
	}
	return os.Getenv(key)
}
