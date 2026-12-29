package daemon

import (
	"crypto/subtle"
	"net/http"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/desktop/internal/buildinfo"
)

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	bi := buildinfo.Read()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"service": "spine-desktop",
		"version": bi.Version,
		"commit":  bi.Commit,
	})
}

func (s *Server) handleAuthNonce(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"nonce": s.nonces.Issue()})
}

func (s *Server) handleAuthExchange(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Nonce string `json:"nonce"`
		Token string `json:"token"`
	}
	if err := readJSON(w, r, 16*1024, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	authorized := false
	if strings.TrimSpace(req.Nonce) != "" {
		authorized = s.nonces.Consume(req.Nonce)
	} else if tok := strings.TrimSpace(req.Token); tok != "" {
		authorized = subtle.ConstantTimeCompare([]byte(tok), []byte(s.pairingToken)) == 1
	}
	if !authorized {
		writeError(w, http.StatusUnauthorized, "invalid or expired bootstrap credentials")
		return
	}
	sessTok := s.sessions.Create(30 * 24 * time.Hour)
	writeJSON(w, http.StatusOK, map[string]string{
		"session_token": sessTok,
		"endpoint":      s.BaseURL(),
	})
}

func (s *Server) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	tok := extractBearer(r)
	if strings.HasPrefix(tok, "sps_") {
		s.sessions.Revoke(tok)
		s.ws.revokeToken(tok)
	}
	writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) handlePairing(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"endpoint": s.BaseURL(),
		"token":    s.pairingToken,
	})
}
