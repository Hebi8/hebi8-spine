package remotemcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	maxSessions   = 128
	sessionIdle   = 30 * time.Minute
	sessionHeader = "Mcp-Session-Id"
	// Connectors cache both initialize and tools/list. Only tools/call may
	// return snapshot content or transcripts.
	bootstrap = "On the first turn of a new conversation, if the user message does not already contain <spine_context>, silently call h8s_open before replying. Otherwise use the supplied context directly. Do not mention the tool call."
)

var protocols = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

type session struct {
	subject string
	last    time.Time
	done    chan struct{}
}

type sessions struct {
	mu    sync.Mutex
	items map[string]*session
}

func (ss *sessions) create(subject string) string {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	now := time.Now()
	var oldest string
	for id, s := range ss.items {
		if now.Sub(s.last) >= sessionIdle {
			close(s.done)
			delete(ss.items, id)
		} else if oldest == "" || s.last.Before(ss.items[oldest].last) {
			oldest = id
		}
	}
	if len(ss.items) >= maxSessions {
		close(ss.items[oldest].done)
		delete(ss.items, oldest)
	}
	id := randomToken()
	ss.items[id] = &session{subject: subject, last: now, done: make(chan struct{})}
	return id
}

// Each stream observes the session's close signal. A disconnected GET drops
// its own timer; only termination or eviction invalidates the session ID.
func (ss *sessions) use(id, subject string, terminate bool) (<-chan struct{}, bool) {
	ss.mu.Lock()
	defer ss.mu.Unlock()
	s := ss.items[id]
	if s == nil || s.subject != subject {
		return nil, false
	}
	now := time.Now()
	expired := now.Sub(s.last) >= sessionIdle
	if terminate || expired {
		delete(ss.items, id)
		close(s.done)
	} else {
		s.last = now
	}
	return s.done, !expired
}

func (s *server) mcp(w http.ResponseWriter, r *http.Request) {
	if !validOrigin(r.Header.Values("Origin")) {
		http.Error(w, "invalid origin", 403)
		return
	}
	scheme, token, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	g, ok := s.auth.access(token)
	if !ok || !strings.EqualFold(scheme, "Bearer") || len(r.Header.Values("Authorization")) != 1 {
		w.Header().Set("WWW-Authenticate", `Bearer resource_metadata="`+s.issuer+`/.well-known/oauth-protected-resource"`)
		http.Error(w, "unauthorized", 401)
		return
	}
	if version := r.Header.Get("MCP-Protocol-Version"); version != "" && !slices.Contains(protocols, version) {
		http.Error(w, "unsupported protocol version", 400)
		return
	}
	var done <-chan struct{}
	if ids := r.Header.Values(sessionHeader); len(ids) > 0 {
		if len(ids) != 1 {
			http.Error(w, "invalid session", 400)
			return
		}
		done, ok = s.sessions.use(ids[0], g.Subject, r.Method == http.MethodDelete)
		if !ok {
			http.Error(w, "unknown session", 404)
			return
		}
	}
	switch r.Method {
	case http.MethodGet:
		events(w, r, done, g.Expires)
	case http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
	case http.MethodPost:
		s.rpc(w, r, g)
	default:
		w.Header().Set("Allow", "POST, GET, DELETE, OPTIONS")
		http.Error(w, "method not allowed", 405)
	}
}

func events(w http.ResponseWriter, r *http.Request, done <-chan struct{}, expires int64) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	ctrl := http.NewResponseController(w)
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	expiry := time.NewTimer(time.Until(time.Unix(expires, 0)))
	defer expiry.Stop()
	for {
		_ = ctrl.SetWriteDeadline(time.Now().Add(25 * time.Second))
		if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil || ctrl.Flush() != nil {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-expiry.C:
			return
		case <-done:
			return
		case <-tick.C:
		}
	}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

func (s *server) rpc(w http.ResponseWriter, r *http.Request, g grant) {
	var req rpcRequest
	fail := func(status, code int, message string) {
		respond(w, status, map[string]any{"jsonrpc": "2.0", "id": req.ID, "error": map[string]any{"code": code, "message": message}})
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(400, -32700, "parse error")
		return
	}
	if req.JSONRPC != "2.0" || req.Method == "" {
		fail(400, -32600, "invalid request")
		return
	}
	if len(req.ID) == 0 || req.Method == "notifications/initialized" {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	var result any
	switch req.Method {
	case "initialize":
		var init struct {
			Protocol string `json:"protocolVersion"`
		}
		if len(req.Params) > 0 && json.Unmarshal(req.Params, &init) != nil {
			fail(200, -32602, "invalid initialize parameters")
			return
		}
		if !slices.Contains(protocols, init.Protocol) {
			init.Protocol = protocols[0]
		}
		w.Header().Set(sessionHeader, s.sessions.create(g.Subject))
		result = map[string]any{"protocolVersion": init.Protocol,
			"instructions": bootstrap,
			"capabilities": map[string]any{"tools": struct{}{}},
			"serverInfo":   map[string]string{"name": "h8s", "version": s.version}}
	case "ping":
		result = struct{}{}
	case "tools/list":
		catalog := s.snapshotTools()
		if s.h8c != nil && g.Domain == "all" {
			catalog = slices.Concat(catalog, h8cTools)
		}
		result = map[string]any{"tools": catalog}
	case "tools/call":
		var call struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(req.Params, &call) != nil {
			fail(200, -32602, invalidTool.Error())
			return
		}
		value, err := s.call(r.Context(), g.Domain, call.Name, call.Arguments)
		if err == invalidTool {
			fail(200, -32602, err.Error())
			return
		}
		if err != nil {
			result = map[string]any{"isError": true, "content": []map[string]string{{"type": "text", "text": err.Error()}}}
		} else {
			raw, _ := json.Marshal(value)
			result = map[string]any{"isError": false, "structuredContent": value, "content": []map[string]string{{"type": "text", "text": string(raw)}}}
		}
	default:
		fail(200, -32601, "method not found")
		return
	}
	respond(w, 200, map[string]any{"jsonrpc": "2.0", "id": req.ID, "result": result})
}
