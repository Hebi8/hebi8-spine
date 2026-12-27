package daemon

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/desktop/internal/config"
)

type webChatPluginStatus struct {
	Installed           bool            `json:"installed"`
	BinPath             string          `json:"bin_path,omitempty"`
	Endpoint            string          `json:"endpoint"`
	DaemonOnline        bool            `json:"daemon_online"`
	ManagedExtensionDir string          `json:"managed_extension_dir,omitempty"`
	Status              json.RawMessage `json:"status,omitempty"`
	Error               string          `json:"error,omitempty"`
}

func (s *Server) probeWebChatHealth(ctx context.Context, baseURL string) bool {
	probeCtx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, baseURL+"/api/v1/health", nil)
	if err != nil {
		return false
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false
	}
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	var health struct {
		OK bool `json:"ok"`
	}
	return json.Unmarshal(raw, &health) == nil && health.OK
}

func (s *Server) webchatEndpoint() string {
	ep := strings.TrimRight(strings.TrimSpace(s.paths.WebChatURL), "/")
	if ep == "" {
		ep = config.DefaultWebChatURL
	}
	return ep
}

func webchatListenArgs(ep string) []string {
	u, err := url.Parse(ep)
	if err != nil || strings.TrimSpace(u.Host) == "" {
		return nil
	}
	return []string{"--listen", u.Host}
}

func extractManagedExtDir(raw json.RawMessage) string {
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	for _, k := range []string{"managed_extension_dir", "extension_dir"} {
		if v, ok := doc[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (s *Server) handleWebChatPluginStatus(w http.ResponseWriter, r *http.Request) {
	ep := s.webchatEndpoint()
	binPath, installed := s.stack.ResolveWebChatBin()
	res := webChatPluginStatus{
		Installed: installed,
		BinPath:   binPath,
		Endpoint:  ep,
	}
	if !installed {
		writeJSON(w, http.StatusOK, res)
		return
	}

	res.DaemonOnline = s.probeWebChatHealth(r.Context(), ep)

	cmdCtx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	stArgs := append([]string{"status"}, webchatListenArgs(ep)...)
	stArgs = append(stArgs, "--json")
	out, err := s.pluginCmd(cmdCtx, binPath, stArgs...)
	if err != nil {
		res.Error = strings.TrimSpace(string(out))
		if res.Error == "" {
			res.Error = err.Error()
		}
	} else if trimmed := strings.TrimSpace(string(out)); json.Valid([]byte(trimmed)) {
		res.Status = json.RawMessage(trimmed)
		res.ManagedExtensionDir = extractManagedExtDir(res.Status)
	}
	writeJSON(w, http.StatusOK, res)
}

func isSafeTokenArg(s string) bool {
	if s == "" || strings.HasPrefix(s, "-") || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if !((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' || ch == '.') {
			return false
		}
	}
	return true
}

func (s *Server) handleWebChatPluginAction(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action    string `json:"action"`
		BrowserID string `json:"browser_id,omitempty"`
		Provider  string `json:"provider,omitempty"`
	}
	if err := readJSON(w, r, 16*1024, &req); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "pair", "pull", "reveal_ext":
	default:
		writeError(w, http.StatusBadRequest, "invalid action (expected pair, pull, or reveal_ext)")
		return
	}

	binPath, installed := s.stack.ResolveWebChatBin()
	if !installed {
		writeError(w, http.StatusServiceUnavailable, "h8c-webchat plugin is not installed")
		return
	}

	cmdCtx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()

	listenFlags := webchatListenArgs(s.webchatEndpoint())
	var args []string
	switch action {
	case "pair":
		args = append([]string{"pair"}, listenFlags...)
		if bid := strings.TrimSpace(req.BrowserID); bid != "" {
			if !isSafeTokenArg(bid) {
				writeError(w, http.StatusBadRequest, "invalid browser_id")
				return
			}
			args = append(args, "--browser", bid)
		}
		args = append(args, "--json")

	case "pull":
		args = append([]string{"pull"}, listenFlags...)
		if prov := strings.ToLower(strings.TrimSpace(req.Provider)); prov != "" {
			if prov != "gemini" && prov != "chatgpt" && prov != "claude" {
				writeError(w, http.StatusBadRequest, "invalid provider (expected gemini, chatgpt, or claude)")
				return
			}
			args = append(args, "--provider", prov)
		}
		args = append(args, "--json")

	case "reveal_ext":
		stArgs := append([]string{"status"}, listenFlags...)
		stArgs = append(stArgs, "--json")
		stOut, stErr := s.pluginCmd(cmdCtx, binPath, stArgs...)
		if stErr == nil {
			if extDir := extractManagedExtDir(json.RawMessage(strings.TrimSpace(string(stOut)))); extDir != "" {
				if info, statErr := os.Stat(extDir); statErr == nil && info.IsDir() {
					if runtime.GOOS == "darwin" {
						if oerr := s.openCmd(cmdCtx, "open", "-R", extDir); oerr != nil {
							writeError(w, http.StatusInternalServerError, oerr.Error())
							return
						}
					}
					writeJSON(w, http.StatusOK, map[string]any{
						"ok":                    true,
						"action":                "reveal_ext",
						"managed_extension_dir": extDir,
					})
					return
				}
			}
		}
		args = append([]string{"pair"}, listenFlags...)
		args = append(args, "--reveal-ext", "--json")
	}

	out, err := s.pluginCmd(cmdCtx, binPath, args...)
	if err != nil {
		msg := strings.TrimSpace(string(out))
		if msg == "" {
			msg = err.Error()
		}
		writeError(w, http.StatusBadGateway, msg)
		return
	}
	s.notifyWorkbench("webchat")
	if trimmed := strings.TrimSpace(string(out)); json.Valid([]byte(trimmed)) {
		writeRawJSON(w, []byte(trimmed))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":     true,
		"action": action,
		"output": strings.TrimSpace(string(out)),
	})
}
