package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/buildinfo"
	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/record"
	"github.com/Hebi8/hebi8-spine/internal/syncer"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

const ProtocolVersion = "2024-11-05"

// Options configures the stdio MCP server context.
type Options struct {
	Version          string
	Scope            string
	Domain           string
	SessionKey       string
	Cwd              string
	DisableSpawnSync bool
	Getenv           func(string) string
	ParentCwdFn      func() string
	NowFn            func() time.Time
}

// ToolDefinition models an MCP tools/list entry.
type ToolDefinition struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
}

// ToolDefinitions returns the 2 compact MCP tools (schema + descriptions < 450 tokens).
func ToolDefinitions() []ToolDefinition {
	return []ToolDefinition{
		{
			Name:        "h8s_recall",
			Description: "Read-only lookup across local snapshot+outbox (rules, open_works, marks, notes) with domain isolation and lexicon expansion.",
			InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"scope":{"type":"string"},"domain":{"type":"string"},"include_retracted":{"type":"boolean"},"include_superseded":{"type":"boolean"}}}`),
		},
		{
			Name:        "h8s_record",
			Description: "Explicitly record rule, note, handoff, retract (note ID or slot:<key>), or proposal verdict (approve|reject with expected_created_at). Rune caps: statement<=140, premise<=90 (note<=100); title<=60, decision<=180, tech_why<=180, human_quote<=90; summary<=160, next_step<=140; reason<=120.",
			InputSchema: json.RawMessage(`{"type":"object","required":["action"],"properties":{"action":{"type":"string","enum":["rule","note","handoff","retract","proposal"]},"session_key":{"type":"string"},"scope":{"type":"string"},"domain":{"type":"string"},"slot_key":{"type":"string"},"category":{"type":"string","enum":["redline","intentional","lexicon","preference"]},"scope_filter":{"type":"string"},"statement":{"type":"string"},"premise":{"type":"string"},"kind":{"type":"string"},"status_tag":{"type":"string"},"title":{"type":"string"},"decision":{"type":"string"},"tech_why":{"type":"string"},"human_quote":{"type":"string"},"supersedes_id":{"type":"string"},"work_key":{"type":"string"},"summary":{"type":"string"},"next_step":{"type":"string"},"status":{"type":"string","enum":["open","done"]},"target_id":{"type":"string"},"verdict":{"type":"string","enum":["approve","reject"]},"expected_created_at":{"type":"integer"},"reason":{"type":"string"}}}`),
		},
	}
}

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Server serves JSON-RPC 2.0 MCP over stdio, auto-supporting both Content-Length and JSONL framing.
type Server struct {
	paths       config.Paths
	cfg         *config.Config
	reader      *spine.Reader
	opts        Options
	node        config.NodeIdentity
	cwd         string
	scope       string
	startedAtMs int64
	getenv      func(string) string
	parentCwdFn func() string
	nowFn       func() time.Time

	mu                sync.Mutex
	establishedNative string
}

// NewServer constructs a local stdio MCP server and eagerly validates any active native
// session binding so parent identity is established before later nested child CLIs start.
func NewServer(paths config.Paths, cfg *config.Config, reader *spine.Reader, opts Options) *Server {
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	parentCwdFn := opts.ParentCwdFn
	if parentCwdFn == nil {
		parentCwdFn = defaultParentCwd
	}
	nowFn := opts.NowFn
	if nowFn == nil {
		nowFn = time.Now
	}

	home, _ := os.UserHomeDir()
	userCfgDir, _ := os.UserConfigDir()
	node := config.ResolveNodeIdentityWithEnv(cfg, getenv, home, userCfgDir)

	cwd := strings.TrimSpace(opts.Cwd)
	if cwd == "" {
		cwd = strings.TrimSpace(getenv("CLAUDE_PROJECT_DIR"))
	}
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	cwd = cleanDir(cwd)

	explicitScope := strings.TrimSpace(opts.Scope)
	envScope := strings.TrimSpace(getenv("H8S_SCOPE"))
	scopeInfo := spine.ResolveScopeWithEnv(cfg, cwd, explicitScope, envScope, "", getenv)
	scope := scopeInfo.Scope

	startedAtMs := nowFn().UnixMilli()
	if strings.TrimSpace(opts.Cwd) == "" && explicitScope == "" && envScope == "" && scope == "workspace:general" {
		if ppidCwd := cleanDir(parentCwdFn()); ppidCwd != "" {
			ppidScope := spine.ResolveScopeWithEnv(cfg, ppidCwd, "", "", "", getenv).Scope
			if ppidScope != "workspace:general" {
				cwd = ppidCwd
				scope = ppidScope
			} else if hasActiveWorkspaceCwd(paths, node.NodeID, ppidCwd, startedAtMs) {
				cwd = ppidCwd
			}
		}
	}

	srv := &Server{
		paths:       paths,
		cfg:         cfg,
		reader:      reader,
		opts:        opts,
		node:        node,
		cwd:         cwd,
		scope:       scope,
		startedAtMs: startedAtMs,
		getenv:      getenv,
		parentCwdFn: parentCwdFn,
		nowFn:       nowFn,
	}
	srv.primeNativeIdentity(startedAtMs)
	return srv
}

// Serve loops over incoming JSON-RPC messages from in and writes responses to out until EOF or ctx cancellation.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	br := bufio.NewReaderSize(in, 64*1024)
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		msg, framed, err := readMessage(br)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if len(msg) == 0 {
			continue
		}
		resp, shouldReply := s.handleMessage(ctx, msg)
		if !shouldReply {
			continue
		}
		if err := writeMessage(out, resp, framed); err != nil {
			return err
		}
	}
}

func readMessage(br *bufio.Reader) (payload []byte, contentLengthFramed bool, err error) {
	// Skip empty lines / leading CR/LF/spaces before next message.
	for {
		b, err := br.Peek(1)
		if err != nil {
			return nil, false, err
		}
		if b[0] == '\r' || b[0] == '\n' || b[0] == ' ' || b[0] == '\t' {
			_, _ = br.ReadByte()
			continue
		}
		if b[0] == '{' || b[0] == '[' {
			line, err := br.ReadBytes('\n')
			if err != nil && !errors.Is(err, io.EOF) {
				return nil, false, err
			}
			return []byte(strings.TrimSpace(string(line))), false, nil
		}
		break
	}

	// Content-Length header framing.
	contentLen := -1
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			return nil, true, err
		}
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			break
		}
		k, v, ok := strings.Cut(trimmed, ":")
		if ok && strings.EqualFold(strings.TrimSpace(k), "Content-Length") {
			n, perr := strconv.Atoi(strings.TrimSpace(v))
			if perr != nil || n < 0 {
				return nil, true, fmt.Errorf("invalid Content-Length %q", v)
			}
			contentLen = n
		}
	}
	if contentLen < 0 {
		return nil, true, fmt.Errorf("missing Content-Length header")
	}
	buf := make([]byte, contentLen)
	if _, err := io.ReadFull(br, buf); err != nil {
		return nil, true, err
	}
	return buf, true, nil
}

func writeMessage(w io.Writer, resp rpcResponse, contentLengthFramed bool) error {
	data, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	if contentLengthFramed {
		_, err = fmt.Fprintf(w, "Content-Length: %d\r\n\r\n%s", len(data), data)
		return err
	}
	data = append(data, '\n')
	_, err = w.Write(data)
	return err
}

func (s *Server) handleMessage(ctx context.Context, raw []byte) (rpcResponse, bool) {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      json.RawMessage("null"),
			Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
		}, true
	}

	isNotification := len(req.ID) == 0 || string(req.ID) == "null"
	switch req.Method {
	case "initialize":
		s.primeNativeIdentity(s.nowFn().UnixMilli())
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"protocolVersion": ProtocolVersion,
				"capabilities": map[string]any{
					"tools": map[string]any{},
				},
				"serverInfo": map[string]any{
					"name":    "h8s",
					"version": buildinfo.IntegrationVersion(s.opts.Version),
				},
			},
		}, !isNotification

	case "notifications/initialized", "initialized":
		s.primeNativeIdentity(s.nowFn().UnixMilli())
		return rpcResponse{}, false

	case "ping":
		return rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: map[string]any{}}, !isNotification

	case "tools/list":
		s.primeNativeIdentity(s.nowFn().UnixMilli())
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"tools": ToolDefinitions(),
			},
		}, !isNotification

	case "tools/call":
		var params struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return rpcResponse{
				JSONRPC: "2.0",
				ID:      req.ID,
				Error:   &rpcError{Code: -32602, Message: "invalid tools/call params: " + err.Error()},
			}, !isNotification
		}
		res, isErr := s.callTool(ctx, params.Name, params.Arguments)
		textBytes, _ := json.Marshal(res)
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Result: map[string]any{
				"content": []map[string]any{
					{"type": "text", "text": string(textBytes)},
				},
				"isError": isErr,
			},
		}, !isNotification

	default:
		if isNotification {
			return rpcResponse{}, false
		}
		return rpcResponse{
			JSONRPC: "2.0",
			ID:      req.ID,
			Error:   &rpcError{Code: -32601, Message: "method not found: " + req.Method},
		}, true
	}
}

func (s *Server) callTool(ctx context.Context, name string, args json.RawMessage) (any, bool) {
	switch name {
	case "h8s_recall":
		var p struct {
			Query             string `json:"query"`
			Scope             string `json:"scope"`
			Domain            string `json:"domain"`
			IncludeRetracted  bool   `json:"include_retracted"`
			IncludeSuperseded bool   `json:"include_superseded"`
		}
		if len(args) > 0 && string(args) != "null" {
			if err := json.Unmarshal(args, &p); err != nil {
				return map[string]string{"error": "invalid h8s_recall arguments: " + err.Error()}, true
			}
		}
		nowMs := s.nowFn().UnixMilli()
		wsScope := s.scope
		if strings.TrimSpace(p.Scope) == "" {
			wsScope = s.resolveEffectiveWorkspaceScope(nowMs)
		}
		res, err := s.reader.Recall(ctx, spine.RecallRequest{
			Query:             p.Query,
			WorkspaceScope:    wsScope,
			Scope:             p.Scope,
			Domain:            p.Domain,
			IncludeRetracted:  p.IncludeRetracted,
			IncludeSuperseded: p.IncludeSuperseded,
			NowMs:             nowMs,
		})
		if err != nil {
			return map[string]string{"error": err.Error()}, true
		}
		return res, false

	case "h8s_record":
		var callArgs struct {
			record.Request
			SessionKey string `json:"session_key"`
		}
		if len(args) > 0 && string(args) != "null" {
			if err := json.Unmarshal(args, &callArgs); err != nil {
				return map[string]string{"error": "invalid h8s_record arguments: " + err.Error()}, true
			}
		}
		nowMs := s.nowFn().UnixMilli()
		req := callArgs.Request
		explicitScope := strings.TrimSpace(req.Scope) != "" || strings.TrimSpace(s.opts.Scope) != "" || strings.TrimSpace(s.getenv("H8S_SCOPE")) != ""
		explicitDomain := strings.TrimSpace(req.Domain) != "" || strings.TrimSpace(s.opts.Domain) != ""
		req.ScopeInferred = !explicitScope
		req.DomainInferred = !explicitDomain
		sessionKey, defaultScope, err := s.resolveRecordSessionAndScope(callArgs.SessionKey, req.Scope, nowMs)
		if err != nil {
			return map[string]string{"error": err.Error()}, true
		}
		req.Origin = outbox.OriginMCP
		req.NodeID = s.node.NodeID
		req.NodeName = s.node.NodeName
		req.SessionKey = sessionKey
		if strings.TrimSpace(req.Scope) == "" {
			req.Scope = defaultScope
		}
		if req.Domain == "" && s.opts.Domain != "" {
			req.Domain = s.opts.Domain
		}
		req.NowMs = nowMs

		res, err := record.Execute(ctx, s.paths, s.cfg, s.reader, req)
		if err != nil {
			return map[string]string{"error": err.Error()}, true
		}
		if !s.opts.DisableSpawnSync && syncer.ShouldSpawnBackgroundSync(s.paths, s.cfg, s.getenv("H8S_SYNC_URL"), true, req.NowMs) {
			_ = syncer.SpawnBackgroundSyncReaped()
		}
		return res, false

	default:
		return map[string]string{"error": "unknown tool: " + name}, true
	}
}
