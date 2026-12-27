package daemon

import (
	"net/http"
	"strings"

	"github.com/Hebi8/hebi8-spine/desktop/internal/stack"
)

func (s *Server) handleStackStatus(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	check := q.Get("check") == "1" || strings.EqualFold(q.Get("check"), "true")
	force := q.Get("force") == "1" || strings.EqualFold(q.Get("force"), "true")
	st, err := s.stack.Status(r.Context(), check, force)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, st)
}

func (s *Server) handleStackInstall(w http.ResponseWriter, r *http.Request) {
	var req stack.InstallRequest
	if err := readJSON(w, r, 32*1024, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	res, err := s.stack.Install(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.notifyWorkbench("stack")
	target := strings.ToLower(strings.TrimSpace(req.Target))
	if target == "h8s" || target == "all" || target == "" {
		s.notifyWorkbench("spine")
	}
	if target == "h8c" || target == "all" || target == "" {
		s.notifyWorkbench("h8c")
	}
	if target == "webchat" || target == "all" || target == "" {
		s.notifyWorkbench("webchat")
	}

	writeJSON(w, http.StatusOK, res)
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	if res.RelaunchScheduled && res.AppPath != "" && s.relaunchApp != nil {
		s.relaunchApp(res.AppPath)
	}
}
