package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/host"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/syncer"
	"github.com/Hebi8/hebi8-spine/pkg/opening"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

const (
	HostClaude      = "claude"
	HostCodex       = "codex"
	HostAntigravity = "antigravity"
)

// StdinEnvelope models the common JSON payload delivered by claude, codex, and antigravity hooks.
type StdinEnvelope struct {
	Source               string   `json:"source"`
	HookEventName        string   `json:"hook_event_name"`
	SessionID            string   `json:"session_id"`
	AgentID              string   `json:"agent_id"`
	ConversationID       string   `json:"conversationId"`
	ParentConversationID string   `json:"parentConversationId"`
	IsSubagent           bool     `json:"isSubagent"`
	Cwd                  string   `json:"cwd"`
	WorkspacePaths       []string `json:"workspacePaths"`
	WorkspaceRoots       []string `json:"workspaceRoots"`
}

// Options configures a single `h8s hook <host>` invocation.
type Options struct {
	Host             string
	LauncherID       string
	Subagent         bool
	CwdFlag          string
	ScopeFlag        string
	Stdin            io.Reader
	Stdout           io.Writer
	Getenv           func(string) string
	Now              time.Time
	DisableSpawnSync bool // Optional test knob to avoid spawning external executables
	SpawnSyncFn      func() error
}

// Outcome reports what Run executed (useful for testing and instrumentation).
type Outcome struct {
	NodeID       string
	NodeName     string
	SessionKey   string
	Scope        string
	Domain       string
	PersonaMode  string
	BindOpID     string
	BindWritten  bool
	SyncSpawned  bool
	OutputBytes  int
	EventNameOut string
}

// Run executes the deterministic hot-path session hook (0 network, 0 LLM):
// 1. Parse stdin JSON and derive workspace CWD, session_key, scope, domain, persona_mode
// 2. Lock-free check of deterministic bind op_id in outbox.jsonl and snapshot.db(processed_ops)
// 3. On first bind or changed attribution, append session_bind under outbox.lock with fsync=false
// 4. If persona_mode == "off", write 0 bytes to stdout and return cleanly
// 5. Render opening via pkg/opening and write exact host-specific JSON envelope to stdout
// 6. Trigger detached Setsid background sync when effective transport != "none"
func Run(ctx context.Context, paths config.Paths, cfg *config.Config, reader *spine.Reader, opts Options) (Outcome, error) {
	switch opts.Host {
	case HostClaude, HostCodex, HostAntigravity:
	default:
		return Outcome{}, fmt.Errorf("unsupported hook host %q (expected claude|codex|antigravity)", opts.Host)
	}
	getenv := opts.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	nowMs := now.UnixMilli()

	// Read and parse stdin JSON (empty stdin is tolerated gracefully).
	var env StdinEnvelope
	if opts.Stdin != nil {
		raw, err := io.ReadAll(opts.Stdin)
		if err != nil {
			return Outcome{}, fmt.Errorf("read hook stdin: %w", err)
		}
		if trimmed := strings.TrimSpace(string(raw)); trimmed != "" {
			if err := json.Unmarshal([]byte(trimmed), &env); err != nil {
				return Outcome{}, fmt.Errorf("parse hook stdin json: %w", err)
			}
		}
	}

	// Determine effective event name (strictly echoing stdin.hook_event_name when provided).
	eventName := strings.TrimSpace(env.HookEventName)
	if eventName == "" {
		if opts.Subagent || env.IsSubagent {
			eventName = "SubagentStart"
		} else {
			eventName = "SessionStart"
		}
	}

	// Derive workspace CWD per doc 03 §II.1 exact precedence.
	cwd := resolveHookCwd(opts.CwdFlag, env, getenv)

	// Resolve node identity from h8c node.json -> config.json -> hostname.
	var home, userCfgDir string
	if opts.Getenv == nil {
		home, _ = os.UserHomeDir()
		userCfgDir, _ = os.UserConfigDir()
	} else {
		home, userCfgDir = getenv("HOME"), getenv("XDG_CONFIG_HOME")
	}
	node := config.ResolveNodeIdentityWithEnv(cfg, getenv, home, userCfgDir)

	// Derive session_key per host contract.
	sessionKey := resolveSessionKey(opts.Host, eventName, opts.Subagent, env)
	isSubagent := opts.Subagent || eventName == "SubagentStart" || env.IsSubagent || strings.TrimSpace(env.ParentConversationID) != ""

	// Derive persona_mode per doc 03 §II.5 exact precedence:
	// H8S_MODE > (--subagent | SubagentStart | isSubagent | parentConversationId!="") > interactive.
	// NEVER downgrade based on parent_session_id_envs!
	personaMode := resolvePersonaMode(eventName, opts.Subagent, env, getenv)

	// Resolve scope (<1ms file I/O) and deterministic domain routing.
	scopeInfo := spine.ResolveScopeWithEnv(cfg, cwd, opts.ScopeFlag, getenv("H8S_SCOPE"), "", getenv)
	domain, err := cfg.ResolveDomain(scopeInfo.Scope, strings.TrimSpace(getenv("H8S_DOMAIN")))
	if err != nil {
		// If H8S_DOMAIN violated scope_visibility (e.g., H8S_DOMAIN=life in repo:*), clamp cleanly
		// to the scope's deterministic route so hook startup never fails or leaks across domains.
		domain, _ = cfg.ResolveDomain(scopeInfo.Scope, "")
	}

	signals := host.Identify(cfg, getenv, opts.LauncherID)
	hostSessionID := signals.SessionID
	parentRef := strings.TrimSpace(env.ParentConversationID)
	if parentRef == "" {
		parentRef = host.FirstEnv(cfg.ParentSessionIDEnvs, getenv)
	}

	out := Outcome{
		NodeID:       node.NodeID,
		NodeName:     node.NodeName,
		SessionKey:   sessionKey,
		Scope:        scopeInfo.Scope,
		Domain:       domain,
		PersonaMode:  personaMode,
		EventNameOut: eventName,
	}

	// Deterministic bind op_id + lock-free dedup against outbox.jsonl and snapshot.db(processed_ops).
	if sessionKey != "" {
		var previous outbox.RecentSession
		if paths.CacheDir != "" {
			recent, _ := outbox.ReadRecentSessions(paths.RecentSessionsFile())
			for _, b := range recent {
				if b.NodeID == node.NodeID && b.SessionKey == sessionKey {
					previous = b
					break
				}
			}
		}
		generation, exists, err := bindingGeneration(ctx, reader, node.NodeID, sessionKey, personaMode, previous)
		if err != nil {
			return out, err
		}
		bindOpID := outbox.BindingID(node.NodeID, sessionKey, personaMode, generation)
		// Route changes within the same active period do not invalidate
		// earlier pending writes. Only the matching off receipt does.
		if exists && personaMode != "off" && paths.CacheDir != "" &&
			(previous.Scope != scopeInfo.Scope || previous.Domain != domain || previous.PersonaMode != personaMode) {
			bindOpID = outbox.NewOpID("bind")
			exists = false
		}
		out.BindOpID = bindOpID
		if !exists {
			payload, err := outbox.MarshalPayload(outbox.SessionBindPayload{
				Generation:    generation,
				NodeID:        node.NodeID,
				NodeName:      node.NodeName,
				SessionKey:    sessionKey,
				Host:          opts.Host,
				HostSessionID: hostSessionID,
				Scope:         scopeInfo.Scope,
				Domain:        domain,
				ParentRef:     parentRef,
				PersonaMode:   personaMode,
				BoundAt:       nowMs,
			})
			if err != nil {
				return out, err
			}
			bindOp := outbox.Op{
				V:          outbox.EnvelopeVersion,
				OpID:       bindOpID,
				Kind:       outbox.KindSessionBind,
				Origin:     outbox.OriginHook,
				NodeID:     node.NodeID,
				SessionKey: sessionKey,
				CreatedAt:  nowMs,
				Payload:    payload,
			}
			// session_bind uses fsync=false (page cache only) for <0.1ms subagent fan-out!
			if err := outbox.Append(paths.OutboxLock(), paths.OutboxFile(), bindOp, false); err != nil {
				return out, err
			}
			out.BindWritten = true
		}

		// Always refresh local-only recent session hints (including persona_mode="off")
		// so h8s mcp can resolve local cwd/session hints even after outbox pruning.
		if paths.CacheDir != "" {
			ambientNativeKey := signals.NativeKey
			if isSubagent || ambientNativeKey == sessionKey {
				ambientNativeKey = ""
			}
			_ = outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
				Generation:       generation,
				NodeID:           node.NodeID,
				NodeName:         node.NodeName,
				SessionKey:       sessionKey,
				Host:             opts.Host,
				HostSessionID:    hostSessionID,
				AmbientNativeKey: ambientNativeKey,
				NativeConfirmed:  signals.NativeKey == sessionKey,
				Resume:           !isSubagent && eventName == "SessionStart" && env.Source == "resume",
				InstanceID:       signals.InstanceID,
				Cwd:              cwd,
				Scope:            scopeInfo.Scope,
				Domain:           domain,
				PersonaMode:      personaMode,
				BoundAt:          nowMs,
				UpdatedAt:        nowMs,
			})
		}
	}

	// Trigger detached background sync if effective transport != "none".
	if !opts.DisableSpawnSync && syncer.ShouldSpawnBackgroundSync(paths, cfg, getenv("H8S_SYNC_URL"), out.BindWritten, nowMs) {
		spawnFn := opts.SpawnSyncFn
		if spawnFn == nil {
			spawnFn = syncer.SpawnBackgroundSync
		}
		if err := spawnFn(); err == nil {
			out.SyncSpawned = true
		}
	}

	// In persona_mode == "off", write 0 bytes to stdout and exit 0 cleanly (after recording session_bind).
	if personaMode == "off" {
		return out, nil
	}

	// Load linearizable snapshot + outbox state and render opening.
	st, err := reader.LoadState(ctx, nowMs)
	if err != nil {
		return out, err
	}

	rendered := opening.Render(cfg, st, opening.Options{
		Mode:         personaMode,
		Scope:        scopeInfo.Scope,
		Domain:       domain,
		StackTokens:  scopeInfo.StackTokens,
		MatchedFiles: scopeInfo.MatchedFiles,
		NodeName:     node.NodeName,
		OnlineStatus: syncer.OnlineStatus(paths, cfg, nowMs),
		Now:          now,
	})

	payloadBytes, err := marshalHostEnvelope(opts.Host, eventName, rendered.XML)
	if err != nil {
		return out, err
	}
	if opts.Stdout != nil {
		n, err := opts.Stdout.Write(payloadBytes)
		if err != nil {
			return out, err
		}
		out.OutputBytes = n
	}
	return out, nil
}

// A generation ends at its deterministic off receipt. Resume from the
// local hint where possible. After eviction, the same IDs in outbox and
// processed_ops reconstruct the sequence without relying on wall time.
func bindingGeneration(ctx context.Context, r *spine.Reader, node, key, mode string, prev outbox.RecentSession) (int, bool, error) {
	has := func(mode string, n int) (bool, error) {
		return r.HasOpIDLockFree(ctx, outbox.BindingID(node, key, mode, n))
	}
	g := prev.Generation
	for {
		closed, err := has("off", g)
		if err != nil {
			return 0, false, err
		}
		if !closed {
			break
		}
		g++
	}
	if mode != "off" {
		seen, err := has(mode, g)
		return g, seen, err
	}
	if g > 0 && (prev.SessionKey == "" || prev.PersonaMode == "off") {
		// A repeated close stays in the last closed generation unless an
		// active binding was published since then (e.g. after cache eviction).
		opened, err := has("interactive", g)
		if err == nil && !opened {
			opened, err = has("worker", g)
		}
		if err != nil || !opened {
			return g - 1, true, err
		}
	}
	return g, false, nil
}

func resolveHookCwd(cwdFlag string, env StdinEnvelope, getenv func(string) string) string {
	if s := strings.TrimSpace(cwdFlag); s != "" {
		return s
	}
	if s := strings.TrimSpace(env.Cwd); s != "" {
		return s
	}
	for _, p := range env.WorkspacePaths {
		if s := strings.TrimSpace(p); s != "" {
			return s
		}
	}
	for _, p := range env.WorkspaceRoots {
		if s := strings.TrimSpace(p); s != "" {
			return s
		}
	}
	if s := strings.TrimSpace(getenv("CLAUDE_PROJECT_DIR")); s != "" {
		return s
	}
	wd, _ := os.Getwd()
	return wd
}

func resolveSessionKey(host, eventName string, subagentFlag bool, env StdinEnvelope) string {
	isSubagent := subagentFlag || eventName == "SubagentStart" || env.IsSubagent
	switch host {
	case HostClaude:
		if isSubagent {
			if id := strings.TrimSpace(env.AgentID); id != "" {
				return "claude-code:agent-" + id
			}
			// Never reuse parent session_id in subagent mode (would overwrite parent interactive binding).
			return ""
		}
		if s := strings.TrimSpace(env.SessionID); s != "" {
			return "claude-code:" + s
		}
	case HostCodex:
		if isSubagent {
			if id := strings.TrimSpace(env.AgentID); id != "" {
				return "codex:agent-" + id
			}
			// Never reuse parent session_id in subagent mode (would overwrite parent interactive binding).
			return ""
		}
		if s := strings.TrimSpace(env.SessionID); s != "" {
			return "codex:" + s
		}
	case HostAntigravity:
		cid := strings.TrimSpace(env.ConversationID)
		parentCID := strings.TrimSpace(env.ParentConversationID)
		if isSubagent || parentCID != "" {
			if cid != "" && cid != parentCID {
				return "antigravity:" + cid
			}
			return ""
		}
		if cid != "" {
			return "antigravity:" + cid
		}
		if s := strings.TrimSpace(env.SessionID); s != "" {
			return "antigravity:" + s
		}
	}
	return ""
}

func resolvePersonaMode(eventName string, subagentFlag bool, env StdinEnvelope, getenv func(string) string) string {
	switch strings.ToLower(strings.TrimSpace(getenv("H8S_MODE"))) {
	case "off":
		return "off"
	case "worker":
		return "worker"
	case "interactive":
		return "interactive"
	}
	if subagentFlag || eventName == "SubagentStart" || env.IsSubagent || strings.TrimSpace(env.ParentConversationID) != "" {
		return "worker"
	}
	return "interactive"
}

func marshalHostEnvelope(host, eventName, contextText string) ([]byte, error) {
	encodeNoEscape := func(v any) ([]byte, error) {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(v); err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	}

	switch host {
	case HostAntigravity:
		type sysMsg struct {
			SystemMessage string `json:"systemMessage"`
		}
		type step struct {
			SystemMessage sysMsg `json:"systemMessage"`
		}
		out := struct {
			InjectSteps []step `json:"injectSteps"`
		}{
			InjectSteps: []step{{SystemMessage: sysMsg{SystemMessage: contextText}}},
		}
		return encodeNoEscape(out)

	case HostClaude:
		type hookOut struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		}
		out := struct {
			HookSpecificOutput hookOut `json:"hookSpecificOutput"`
		}{
			HookSpecificOutput: hookOut{
				HookEventName:     eventName,
				AdditionalContext: contextText,
			},
		}
		return encodeNoEscape(out)

	case HostCodex:
		// Strictly adheres to Codex additionalProperties: false schema!
		type hookOut struct {
			HookEventName     string `json:"hookEventName"`
			AdditionalContext string `json:"additionalContext"`
		}
		out := struct {
			Continue           bool    `json:"continue"`
			SuppressOutput     bool    `json:"suppressOutput"`
			HookSpecificOutput hookOut `json:"hookSpecificOutput"`
		}{
			Continue:       true,
			SuppressOutput: true,
			HookSpecificOutput: hookOut{
				HookEventName:     eventName,
				AdditionalContext: contextText,
			},
		}
		return encodeNoEscape(out)

	default:
		return nil, fmt.Errorf("unsupported host %q", host)
	}
}
