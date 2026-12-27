package daemon

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/desktop/internal/spine"
)

func (s *Server) handleSpineView(w http.ResponseWriter, r *http.Request) {
	view, err := s.bridge.LoadView(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleSpineOpen(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	provider := strings.TrimSpace(q.Get("provider"))
	accountKey := strings.TrimSpace(q.Get("account_key"))
	scope := strings.TrimSpace(q.Get("scope"))
	domain := strings.TrimSpace(q.Get("domain"))
	mode := strings.TrimSpace(q.Get("mode"))
	tier := strings.TrimSpace(q.Get("tier"))
	preview := q.Get("preview") == "1"

	var route *spine.WebAccount
	if provider != "" && accountKey != "" {
		resolved, err := s.bridge.ResolveWebRoute(provider, accountKey)
		if err != nil {
			writeError(w, http.StatusInternalServerError, err.Error())
			return
		}
		route = &resolved
		if scope == "" {
			scope = resolved.Scope
		}
		if domain == "" {
			domain = resolved.Domain
		}
		if resolved.InjectMode == "off" && !preview {
			writeJSON(w, http.StatusOK, map[string]any{
				"account":    resolved,
				"xml":        "",
				"characters": 0,
				"sections":   map[string]int{},
			})
			return
		}
	}

	if last := s.lastSpineSync.Load(); time.Since(time.Unix(0, last)) > 2*time.Minute {
		s.spawnBackground(s.syncSpineIfHubEdge)
	}

	openCtx, cancel := context.WithTimeout(r.Context(), 850*time.Millisecond)
	defer cancel()
	payload, err := s.bridge.Opening(openCtx, scope, domain, mode, tier)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if route != nil {
		payload["account"] = *route
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) handleSpineCoreEdit(w http.ResponseWriter, r *http.Request) {
	var req spine.CoreEditRequest
	if err := readJSON(w, r, 1<<20, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	out, err := s.bridge.EditCore(r.Context(), req)
	if errors.Is(err, spine.ErrConflict) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.notifyWorkbench("spine")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": out})
}

func (s *Server) handleSpineRecord(w http.ResponseWriter, r *http.Request) {
	var req spine.RecordRequest
	if err := readJSON(w, r, 1<<20, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if a := strings.TrimSpace(req.Fields["anchor"]); a != "" {
		if req.Action != "note" && req.Action != "rule" {
			writeError(w, http.StatusBadRequest, "anchor is only supported for note and rule records")
			return
		}
		if !strings.HasPrefix(a, "h8c://") {
			writeError(w, http.StatusBadRequest, "anchor must start with h8c://")
			return
		}
		req.Fields["anchor"] = a
	}
	raw, err := s.bridge.Record(r.Context(), req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.notifyWorkbench("spine")
	writeRawJSON(w, raw)
}

func (s *Server) handleSpineRecall(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	res, err := s.bridge.Recall(
		r.Context(),
		q.Get("q"),
		q.Get("domain"),
		q.Get("scope"),
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSpineSync(w http.ResponseWriter, r *http.Request) {
	out, err := s.bridge.Sync(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.notifyWorkbench("spine")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "output": out})
}

func (s *Server) handleSpineCompile(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Stage0Only        bool `json:"stage0_only"`
		DryRun            bool `json:"dry_run"`
		IgnoreQuietWindow bool `json:"ignore_quiet_window"`
	}
	if err := readOptionalJSON(w, r, 16*1024, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var flags []string
	if req.Stage0Only {
		flags = append(flags, "--stage0-only")
	}
	if req.DryRun {
		flags = append(flags, "--dry-run")
	}
	if req.IgnoreQuietWindow {
		flags = append(flags, "--ignore-quiet-window")
	}
	res, err := s.bridge.Compile(r.Context(), flags...)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	if !req.DryRun {
		s.notifyWorkbench("spine")
	}
	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleSpinePrism(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	report, err := s.bridge.LoadPrism(ctx, q.Get("scope"), q.Get("profile"), q.Get("mode"))
	if err != nil {
		if errors.Is(err, spine.ErrInvalidConfig) {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, report)
}

func (s *Server) handleSpineHooksGet(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	raw, err := s.bridge.InspectCLIHooks(ctx)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeRawJSON(w, raw)
}

func (s *Server) handleSpineHooksPost(w http.ResponseWriter, r *http.Request) {
	var req spine.CLIHooksRequest
	if err := readJSON(w, r, 16*1024, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if strings.TrimSpace(req.Action) == "" {
		req.Action = "setup"
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	raw, err := s.bridge.ApplyCLIHooks(ctx, req)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	s.notifyWorkbench("spine")
	writeRawJSON(w, raw)
}

func (s *Server) handleSpineSettingsGet(w http.ResponseWriter, _ *http.Request) {
	cfg, err := s.bridge.LoadConfigSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, cfg)
}

func (s *Server) handleSpineSettingsPut(w http.ResponseWriter, r *http.Request) {
	var patch spine.ConfigSettingsPatch
	if err := readJSON(w, r, 256*1024, &patch); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	cfg, err := s.bridge.SaveConfigSettings(patch)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.notifyWorkbench("spine")
	writeJSON(w, http.StatusOK, cfg)
}
