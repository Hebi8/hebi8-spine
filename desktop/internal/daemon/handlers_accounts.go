package daemon

import (
	"errors"
	"net/http"
	"strings"

	"github.com/Hebi8/hebi8-spine/desktop/internal/spine"
)

func (s *Server) handleListAccounts(w http.ResponseWriter, _ *http.Request) {
	list, err := s.bridge.ListAccounts()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, list)
}

func (s *Server) handlePutAccount(w http.ResponseWriter, r *http.Request) {
	var acct spine.WebAccount
	if err := readJSON(w, r, 64*1024, &acct); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	saved, err := s.bridge.UpsertAccount(acct)
	if errors.Is(err, spine.ErrInvalidAccount) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.notifyWorkbench("accounts")
	writeJSON(w, http.StatusOK, saved)
}

func (s *Server) handleDeleteAccount(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	provider := strings.TrimSpace(q.Get("provider"))
	accountKey := strings.TrimSpace(q.Get("account_key"))
	err := s.bridge.DeleteAccount(provider, accountKey)
	if errors.Is(err, spine.ErrInvalidAccount) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.notifyWorkbench("accounts")
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}
