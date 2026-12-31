package hook

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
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

	transcriptHeadScanBytes = 256 * 1024
	transcriptTailReadBytes = 16 * 1024
)

// StdinEnvelope models the common JSON payload delivered by claude, codex, and antigravity hooks.
type StdinEnvelope struct {
	Source               string   `json:"source"`
	HookEventName        string   `json:"hook_event_name"`
	HookEventNameCamel   string   `json:"hookEventName"`
	SessionID            string   `json:"session_id"`
	AgentID              string   `json:"agent_id"`
	ConversationID       string   `json:"conversationId"`
	ParentConversationID string   `json:"parentConversationId"`
	IsSubagent           bool     `json:"isSubagent"`
	InvocationNum        *int     `json:"invocationNum"`
	Cwd                  string   `json:"cwd"`
	WorkspacePaths       []string `json:"workspacePaths"`
	WorkspaceRoots       []string `json:"workspaceRoots"`
	Prompt               string   `json:"prompt"`
	LastUserInput        string   `json:"lastUserInput"`
	TranscriptPathCamel  string   `json:"transcriptPath"`
	TranscriptPathSnake  string   `json:"transcript_path"`
}

func (e StdinEnvelope) transcriptPath() string {
	if s := strings.TrimSpace(e.TranscriptPathCamel); s != "" {
		return s
	}
	return strings.TrimSpace(e.TranscriptPathSnake)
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

// Run executes the deterministic hot-path Dual-Beat hook (0 network, 0 LLM):
// - SessionStart / SubagentStart: bind session, render intent-ranked <spine_context>, record EpochShownIDs
// - PreInvocation (antigravity): checkpoint re-render with full <spine_context>, or mid-epoch ephemeral volatile tail
// - UserPromptSubmit (claude/codex): mid-epoch volatile tail recall for unseen high-confidence hits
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

	// Determine effective event name (supporting both snake_case and camelCase host schemas).
	eventName := strings.TrimSpace(env.HookEventName)
	if eventName == "" {
		eventName = strings.TrimSpace(env.HookEventNameCamel)
	}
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

	var previous outbox.RecentSession
	if sessionKey != "" && paths.CacheDir != "" {
		recent, _ := outbox.ReadRecentSessions(paths.RecentSessionsFile())
		for _, b := range recent {
			if b.NodeID == node.NodeID && b.SessionKey == sessionKey {
				previous = b
				break
			}
		}
	}

	// Derive persona_mode: H8S_MODE > subagent signals > declarative WorkerFirstMessageRegex > interactive.
	// NEVER downgrade based on parent_session_id_envs!
	personaMode := resolvePersonaMode(cfg, eventName, opts.Subagent, env, previous, getenv)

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

	fallbackRecent := outbox.RecentSession{
		BindNonce:     previous.BindNonce,
		NodeID:        node.NodeID,
		NodeName:      node.NodeName,
		SessionKey:    sessionKey,
		Host:          opts.Host,
		HostSessionID: hostSessionID,
		InstanceID:    signals.InstanceID,
		Cwd:           cwd,
		Scope:         scopeInfo.Scope,
		Domain:        domain,
		PersonaMode:   personaMode,
		BoundAt:       nowMs,
		UpdatedAt:     nowMs,
	}

	// ------------------------------------------------------------------------
	// Mid-epoch Beat 2: Antigravity PreInvocation (checkpoint re-rank or volatile tail)
	// ------------------------------------------------------------------------
	if eventName == "PreInvocation" && opts.Host == HostAntigravity {
		return runPreInvocation(ctx, paths, cfg, reader, opts, env, node, scopeInfo, domain, personaMode, isSubagent, previous, fallbackRecent, getenv, now, out)
	}

	// ------------------------------------------------------------------------
	// Mid-epoch Beat 2: Claude / Codex UserPromptSubmit (volatile tail)
	// ------------------------------------------------------------------------
	if eventName == "UserPromptSubmit" && (opts.Host == HostClaude || opts.Host == HostCodex) {
		return runUserPromptSubmit(ctx, paths, cfg, reader, opts, env, node, scopeInfo, personaMode, previous, fallbackRecent, now, out)
	}

	// ------------------------------------------------------------------------
	// Epoch Beat 1: SessionStart / SubagentStart
	// ------------------------------------------------------------------------
	var generation int
	var activeNonce string
	var storedNonce string
	if sessionKey != "" {
		var exists bool
		generation, exists, err = bindingGeneration(ctx, reader, node.NodeID, sessionKey, personaMode, previous)
		if err != nil {
			return out, err
		}
		var outboxGen int
		var closedOff bool
		activeNonce, outboxGen, closedOff, err = recoverActiveBindNonce(ctx, reader, paths.OutboxFile(), node.NodeID, sessionKey, previous)
		if err != nil {
			return out, err
		}
		if closedOff && personaMode != "off" {
			if outboxGen >= generation {
				generation = outboxGen + 1
			}
		} else if outboxGen > generation {
			generation = outboxGen
		}
		if personaMode != "off" && previous.SessionKey == sessionKey && previous.PersonaMode == "off" && previous.BindNonce != "" && previous.Generation >= generation {
			generation = previous.Generation + 1
		}
		if personaMode != "off" {
			if closedOff || activeNonce == "" {
				activeNonce = outbox.NewBindNonce()
			}
		} else if activeNonce == "" && previous.SessionKey == sessionKey && previous.BindNonce != "" {
			activeNonce = previous.BindNonce
		}
		storedNonce = activeNonce
		bindOpID := outbox.BindingIDWithNonce(node.NodeID, sessionKey, personaMode, generation, activeNonce)
		if activeNonce != "" {
			exists, err = reader.HasOpIDLockFree(ctx, bindOpID)
			if err != nil {
				return out, err
			}
		}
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
				BindNonce:     activeNonce,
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
	}

	upsertRecent := func(shownIDs []string, resetShown bool) {
		if sessionKey == "" || paths.CacheDir == "" {
			return
		}
		ambientNativeKey := signals.NativeKey
		if isSubagent || ambientNativeKey == sessionKey {
			ambientNativeKey = ""
		}
		_ = outbox.UpsertRecentSession(paths.RecentSessionsLock(), paths.RecentSessionsFile(), outbox.RecentSession{
			Generation:       generation,
			BindNonce:        storedNonce,
			NodeID:           node.NodeID,
			NodeName:         node.NodeName,
			SessionKey:       sessionKey,
			Host:             opts.Host,
			HostSessionID:    hostSessionID,
			AmbientNativeKey: ambientNativeKey,
			NativeConfirmed:  signals.NativeKey == sessionKey,
			Resume:           !isSubagent && eventName == "SessionStart" && env.Source == "resume",
			ResetEpochShown:  resetShown,
			InstanceID:       signals.InstanceID,
			Cwd:              cwd,
			Scope:            scopeInfo.Scope,
			Domain:           domain,
			PersonaMode:      personaMode,
			EpochShownIDs:    shownIDs,
			BoundAt:          nowMs,
			UpdatedAt:        nowMs,
		})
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

	// In persona_mode == "off", refresh recent_sessions.json, write 0 bytes to stdout, and exit 0 cleanly.
	if personaMode == "off" {
		upsertRecent(nil, false)
		return out, nil
	}

	// Load linearizable snapshot + outbox state and render intent-ranked opening.
	st, err := reader.LoadOpeningState(ctx, nowMs, scopeInfo.Scope)
	if err != nil {
		upsertRecent(nil, false)
		return out, err
	}

	epochIntent := extractEpochIntent(env, getenv)
	rendered := opening.Render(cfg, st, opening.Options{
		Mode:         personaMode,
		Scope:        scopeInfo.Scope,
		Domain:       domain,
		Query:        epochIntent,
		StackTokens:  scopeInfo.StackTokens,
		MatchedFiles: scopeInfo.MatchedFiles,
		NodeName:     node.NodeName,
		OnlineStatus: syncer.OnlineStatus(paths, cfg, nowMs),
		Now:          now,
	})

	upsertRecent(rendered.ShownIDs, true)

	payloadBytes, err := marshalHostEnvelope(opts.Host, eventName, rendered.XML)
	if err != nil {
		return out, err
	}
	if err := writeOut(opts.Stdout, payloadBytes, &out); err != nil {
		return out, err
	}
	return out, nil
}

func runPreInvocation(
	ctx context.Context,
	paths config.Paths,
	cfg *config.Config,
	reader *spine.Reader,
	opts Options,
	env StdinEnvelope,
	node config.NodeIdentity,
	scopeInfo spine.ScopeInfo,
	domain string,
	personaMode string,
	isSubagent bool,
	previous outbox.RecentSession,
	fallbackRecent outbox.RecentSession,
	getenv func(string) string,
	now time.Time,
	out Outcome,
) (Outcome, error) {
	empty := []byte("{}\n")
	if personaMode == "off" || isSubagent {
		return out, writeOut(opts.Stdout, empty, &out)
	}

	nowMs := now.UnixMilli()
	cpFound, cpSummary := scanAntigravityCheckpoint(env.transcriptPath())
	if cpFound {
		st, err := reader.LoadOpeningState(ctx, nowMs, scopeInfo.Scope)
		if err != nil {
			return out, err
		}
		query := joinNonEmpty(getenv("H8S_INTENT"), cpSummary, env.LastUserInput)
		rendered := opening.Render(cfg, st, opening.Options{
			Mode:         personaMode,
			Scope:        scopeInfo.Scope,
			Domain:       domain,
			Query:        query,
			StackTokens:  scopeInfo.StackTokens,
			MatchedFiles: scopeInfo.MatchedFiles,
			NodeName:     node.NodeName,
			OnlineStatus: syncer.OnlineStatus(paths, cfg, nowMs),
			Now:          now,
		})
		if out.SessionKey != "" && paths.CacheDir != "" {
			_ = outbox.UpdateRecentSessionEpochShown(
				paths.RecentSessionsLock(), paths.RecentSessionsFile(),
				node.NodeID, out.SessionKey, rendered.ShownIDs, true, nowMs, fallbackRecent,
			)
		}
		payloadBytes, err := marshalHostEnvelope(HostAntigravity, "PreInvocation", rendered.XML)
		if err != nil {
			return out, err
		}
		return out, writeOut(opts.Stdout, payloadBytes, &out)
	}

	// Gate per-turn volatile tail on the initial model call of a turn (invocationNum == 0)
	// so multi-tool-call loops do not re-trigger turn recall on follow-up invocations.
	if env.InvocationNum != nil && *env.InvocationNum > 0 {
		return out, writeOut(opts.Stdout, empty, &out)
	}
	if cfg.Budgets.TailRecallMax <= 0 || strings.TrimSpace(env.LastUserInput) == "" {
		return out, writeOut(opts.Stdout, empty, &out)
	}

	st, err := reader.LoadState(ctx, nowMs)
	if err != nil {
		return out, err
	}
	tr := opening.RenderTurnRecall(cfg, st, opening.TurnRecallOptions{
		Mode:        personaMode,
		Scope:       scopeInfo.Scope,
		Query:       env.LastUserInput,
		StackTokens: scopeInfo.StackTokens,
		ExcludeIDs:  previous.EpochShownIDs,
		Now:         now,
	})
	if tr.XML == "" {
		return out, writeOut(opts.Stdout, empty, &out)
	}
	if out.SessionKey != "" && paths.CacheDir != "" {
		_ = outbox.UpdateRecentSessionEpochShown(
			paths.RecentSessionsLock(), paths.RecentSessionsFile(),
			node.NodeID, out.SessionKey, tr.IncludedIDs, false, nowMs, fallbackRecent,
		)
	}
	payloadBytes, err := marshalAntigravityEphemeral(tr.XML)
	if err != nil {
		return out, err
	}
	return out, writeOut(opts.Stdout, payloadBytes, &out)
}

func runUserPromptSubmit(
	ctx context.Context,
	paths config.Paths,
	cfg *config.Config,
	reader *spine.Reader,
	opts Options,
	env StdinEnvelope,
	node config.NodeIdentity,
	scopeInfo spine.ScopeInfo,
	personaMode string,
	previous outbox.RecentSession,
	fallbackRecent outbox.RecentSession,
	now time.Time,
	out Outcome,
) (Outcome, error) {
	empty := []byte("{}\n")
	if opts.Host == HostCodex {
		empty = []byte(`{"continue":true,"suppressOutput":true}` + "\n")
	}
	if personaMode == "off" || cfg.Budgets.TailRecallMax <= 0 || strings.TrimSpace(env.Prompt) == "" {
		return out, writeOut(opts.Stdout, empty, &out)
	}

	nowMs := now.UnixMilli()
	st, err := reader.LoadState(ctx, nowMs)
	if err != nil {
		return out, err
	}
	tr := opening.RenderTurnRecall(cfg, st, opening.TurnRecallOptions{
		Mode:        personaMode,
		Scope:       scopeInfo.Scope,
		Query:       env.Prompt,
		StackTokens: scopeInfo.StackTokens,
		ExcludeIDs:  previous.EpochShownIDs,
		Now:         now,
	})
	if tr.XML == "" {
		return out, writeOut(opts.Stdout, empty, &out)
	}
	if out.SessionKey != "" && paths.CacheDir != "" {
		_ = outbox.UpdateRecentSessionEpochShown(
			paths.RecentSessionsLock(), paths.RecentSessionsFile(),
			node.NodeID, out.SessionKey, tr.IncludedIDs, false, nowMs, fallbackRecent,
		)
	}
	payloadBytes, err := marshalHostEnvelope(opts.Host, "UserPromptSubmit", tr.XML)
	if err != nil {
		return out, err
	}
	return out, writeOut(opts.Stdout, payloadBytes, &out)
}

func writeOut(w io.Writer, data []byte, out *Outcome) error {
	if w == nil {
		return nil
	}
	n, err := w.Write(data)
	if err != nil {
		return err
	}
	out.OutputBytes = n
	return nil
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

// recoverActiveBindNonce returns the active binding nonce (if any), its generation,
// and whether the latest observed epoch for this session is already closed ("off").
// Reads recent_sessions.json first, falling back to unpruned session_bind and bound MCP ops in outbox.jsonl.
func recoverActiveBindNonce(ctx context.Context, reader *spine.Reader, outboxPath, nodeID, sessionKey string, prev outbox.RecentSession) (string, int, bool, error) {
	checkOpen := func(nonce string, gen int) (string, int, bool, error) {
		if nonce == "" {
			return "", gen, false, nil
		}
		closed, err := reader.HasOpIDLockFree(ctx, outbox.BindingIDWithNonce(nodeID, sessionKey, "off", gen, nonce))
		if err != nil {
			return "", 0, false, err
		}
		if closed {
			return nonce, gen, true, nil
		}
		return nonce, gen, false, nil
	}
	if prev.SessionKey == sessionKey && prev.PersonaMode != "off" && prev.BindNonce != "" {
		return checkOpen(prev.BindNonce, prev.Generation)
	}
	ops, err := outbox.ReadAll(outboxPath)
	if err != nil {
		return "", 0, false, nil
	}
	var candNonce string
	var candGen int
	var candTs int64
	var candOff, found bool
	consider := func(ts int64, gen int, nonce string, isOff bool) {
		if !found || ts > candTs || (ts == candTs && (isOff || !candOff)) {
			candTs, candGen, candNonce, candOff, found = ts, gen, nonce, isOff, true
		}
	}
	for _, op := range ops {
		switch {
		case op.Origin == outbox.OriginHook && op.Kind == outbox.KindSessionBind:
			var p outbox.SessionBindPayload
			if json.Unmarshal(op.Payload, &p) == nil && p.NodeID == nodeID && p.SessionKey == sessionKey {
				consider(p.BoundAt, p.Generation, strings.TrimSpace(p.BindNonce), p.PersonaMode == "off")
			}
		case op.Origin == outbox.OriginMCP && op.NodeID == nodeID && op.SessionKey == sessionKey && op.Caller != nil:
			if n := strings.TrimSpace(op.Caller.BindNonce); n != "" {
				consider(op.CreatedAt, op.Caller.Generation, n, false)
			}
		}
	}
	if !found {
		return "", 0, false, nil
	}
	if candOff {
		return candNonce, candGen, true, nil
	}
	return checkOpen(candNonce, candGen)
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

func resolvePersonaMode(cfg *config.Config, eventName string, subagentFlag bool, env StdinEnvelope, prev outbox.RecentSession, getenv func(string) string) string {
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
	isMidEpoch := eventName == "PreInvocation" || eventName == "UserPromptSubmit"
	if cfg != nil {
		if pat := strings.TrimSpace(cfg.EnvelopeRules.WorkerFirstMessageRegex); pat != "" {
			if re, err := regexp.Compile(pat); err == nil {
				if head := readTranscriptFirstUserText(env.transcriptPath()); head != "" {
					if re.MatchString(head) {
						return "worker"
					}
				} else if !isMidEpoch || prev.SessionKey == "" {
					if (env.Prompt != "" && re.MatchString(env.Prompt)) ||
						(env.LastUserInput != "" && re.MatchString(env.LastUserInput)) {
						return "worker"
					}
				}
			}
		}
	}
	if isMidEpoch && prev.PersonaMode != "" {
		return prev.PersonaMode
	}
	return "interactive"
}

type transcriptStep struct {
	Type          string             `json:"type"`
	Role          string             `json:"role"`
	Status        string             `json:"status"`
	Content       json.RawMessage    `json:"content"`
	Summary       string             `json:"summary"`
	Text          string             `json:"text"`
	Message       *transcriptMsg     `json:"message"`
	Payload       *transcriptPayload `json:"payload"`
	Checkpoint    *checkpointObj     `json:"checkpoint"`
	SystemMessage *sysMsgObj         `json:"systemMessage"`
}

type transcriptPayload struct {
	Type               string            `json:"type"`
	Role               string            `json:"role"`
	Content            json.RawMessage   `json:"content"`
	Message            string            `json:"message"`
	Text               string            `json:"text"`
	Summary            string            `json:"summary"`
	ReplacementHistory []json.RawMessage `json:"replacement_history"`
}

type transcriptMsg struct {
	Role    string          `json:"role"`
	Content json.RawMessage `json:"content"`
}

type checkpointObj struct {
	Summary    string `json:"summary"`
	Content    string `json:"content"`
	UserIntent string `json:"user_intent"`
}

type sysMsgObj struct {
	SystemMessage string `json:"systemMessage"`
	Content       string `json:"content"`
}

func decodeRawText(raw json.RawMessage) string {
	return decodeRawTextFiltered(raw, false)
}

func decodeUserRawText(raw json.RawMessage) string {
	return decodeRawTextFiltered(raw, true)
}

func decodeRawTextFiltered(raw json.RawMessage, skipSyntheticUser bool) string {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return ""
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) == nil {
			if skipSyntheticUser && isSyntheticCodexUserBlock(s) {
				return ""
			}
			return s
		}
		return ""
	}
	if trimmed[0] == '[' {
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if json.Unmarshal(trimmed, &parts) == nil {
			var texts []string
			for _, p := range parts {
				s := strings.TrimSpace(p.Text)
				if s == "" || (skipSyntheticUser && isSyntheticCodexUserBlock(s)) {
					continue
				}
				texts = append(texts, s)
			}
			return strings.Join(texts, "\n")
		}
	}
	return ""
}

func extractStepText(step transcriptStep) string {
	if s := strings.TrimSpace(step.Summary); s != "" {
		return s
	}
	if s := strings.TrimSpace(decodeRawText(step.Content)); s != "" {
		return s
	}
	if s := strings.TrimSpace(step.Text); s != "" {
		return s
	}
	if step.Checkpoint != nil {
		if s := joinNonEmpty(step.Checkpoint.Summary, step.Checkpoint.Content, step.Checkpoint.UserIntent); s != "" {
			return s
		}
	}
	if step.SystemMessage != nil {
		if s := joinNonEmpty(step.SystemMessage.SystemMessage, step.SystemMessage.Content); s != "" {
			return s
		}
	}
	if step.Message != nil {
		if s := strings.TrimSpace(decodeRawText(step.Message.Content)); s != "" {
			return s
		}
	}
	return ""
}

func extractUserStepText(step transcriptStep) string {
	typ := strings.ToUpper(strings.TrimSpace(step.Type))
	role := strings.ToLower(strings.TrimSpace(step.Role))
	if role == "" && step.Message != nil {
		role = strings.ToLower(strings.TrimSpace(step.Message.Role))
	}
	if typ == "USER_INPUT" || strings.HasSuffix(typ, "_USER_INPUT") || role == "user" || typ == "USER" {
		if s := extractStepText(step); !isSyntheticCodexUserBlock(s) {
			return s
		}
		return ""
	}
	if step.Payload == nil {
		return ""
	}
	if typ == "RESPONSE_ITEM" && strings.EqualFold(strings.TrimSpace(step.Payload.Role), "user") {
		return filterNonSyntheticText(decodeUserRawText(step.Payload.Content), step.Payload.Text, step.Payload.Message)
	}
	if typ == "EVENT_MSG" && strings.EqualFold(strings.TrimSpace(step.Payload.Type), "user_message") {
		return filterNonSyntheticText(step.Payload.Message, decodeUserRawText(step.Payload.Content), step.Payload.Text)
	}
	return ""
}

func filterNonSyntheticText(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" && !isSyntheticCodexUserBlock(s) {
			kept = append(kept, s)
		}
	}
	return strings.Join(kept, "\n")
}

func extractCompactionStepText(step transcriptStep) string {
	typ := strings.ToUpper(strings.TrimSpace(step.Type))
	switch {
	case typ == "CHECKPOINT" || strings.HasSuffix(typ, "_CHECKPOINT") || typ == "SUMMARY" || typ == "COMPACT_SUMMARY":
		st := strings.ToUpper(strings.TrimSpace(step.Status))
		if strings.Contains(st, "ERROR") || strings.Contains(st, "CANCEL") || strings.Contains(st, "FAIL") {
			return ""
		}
		return extractStepText(step)
	case typ == "COMPACTED":
		if step.Payload != nil {
			if txt := joinNonEmpty(step.Payload.Message, step.Payload.Summary, decodeRawText(step.Payload.Content), step.Payload.Text); txt != "" {
				return txt
			}
			var hist []string
			for _, rawItem := range step.Payload.ReplacementHistory {
				var item transcriptPayload
				if json.Unmarshal(rawItem, &item) != nil {
					continue
				}
				if strings.EqualFold(strings.TrimSpace(item.Role), "user") {
					if txt := filterNonSyntheticText(decodeUserRawText(item.Content), item.Text, item.Message); txt != "" {
						hist = append(hist, txt)
					}
				}
			}
			if len(hist) > 0 {
				return strings.Join(hist, "\n")
			}
		}
		return extractStepText(step)
	default:
		return ""
	}
}

func isSyntheticCodexUserBlock(s string) bool {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return true
	}
	if strings.HasPrefix(trimmed, "# AGENTS.md instructions for ") {
		return true
	}
	for _, tag := range []string{
		"environment_context",
		"permissions instructions",
		"collaboration_mode",
		"app-context",
		"subagent_notification",
	} {
		if strings.HasPrefix(trimmed, "<"+tag) && strings.HasSuffix(trimmed, "</"+tag+">") {
			return true
		}
	}
	return false
}

// scanAntigravityCheckpoint streams a transcript JSONL file line-by-line (safe for arbitrary
// line sizes) looking for a non-error, non-cancelled CHECKPOINT occurring strictly after
// the last SYSTEM_MESSAGE containing "<spine_context".
func scanAntigravityCheckpoint(path string) (bool, string) {
	if strings.TrimSpace(path) == "" {
		return false, ""
	}
	f, err := os.Open(path)
	if err != nil {
		return false, ""
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 64*1024)
	lastSpineIdx := -1
	lastCheckpointIdx := -1
	lastCheckpointSummary := ""
	lineIdx := 0

	for {
		line, rerr := br.ReadBytes('\n')
		if len(line) > 0 {
			hasCheckpointCue := bytes.Contains(line, []byte("CHECKPOINT")) || bytes.Contains(line, []byte("checkpoint"))
			hasSysMsgCue := bytes.Contains(line, []byte("SYSTEM_MESSAGE")) || bytes.Contains(line, []byte("system_message")) || bytes.Contains(line, []byte("systemMessage"))
			if hasCheckpointCue || hasSysMsgCue {
				var step transcriptStep
				if json.Unmarshal(bytes.TrimSpace(line), &step) == nil {
					typ := strings.ToUpper(strings.TrimSpace(step.Type))
					if typ == "SYSTEM_MESSAGE" || strings.HasSuffix(typ, "_SYSTEM_MESSAGE") {
						if strings.Contains(extractStepText(step), "<spine_context") {
							lastSpineIdx = lineIdx
						}
					} else if typ == "CHECKPOINT" || strings.HasSuffix(typ, "_CHECKPOINT") {
						st := strings.ToUpper(strings.TrimSpace(step.Status))
						if !strings.Contains(st, "ERROR") && !strings.Contains(st, "CANCEL") && !strings.Contains(st, "FAIL") {
							lastCheckpointIdx = lineIdx
							lastCheckpointSummary = extractStepText(step)
						}
					}
				}
			}
			lineIdx++
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			break
		}
	}

	if lastCheckpointIdx >= 0 && lastCheckpointIdx > lastSpineIdx {
		return true, lastCheckpointSummary
	}
	return false, ""
}

// readTranscriptFirstUserText reads up to transcriptHeadScanBytes from path and returns
// the raw text of the first user turn (Turn 1) for WorkerFirstMessageRegex classification.
func readTranscriptFirstUserText(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	br := bufio.NewReaderSize(io.LimitReader(f, transcriptHeadScanBytes), 16*1024)
	for {
		line, rerr := br.ReadBytes('\n')
		if len(line) > 0 {
			var step transcriptStep
			if json.Unmarshal(bytes.TrimSpace(line), &step) == nil {
				if txt := extractUserStepText(step); txt != "" {
					return txt
				}
			}
		}
		if rerr != nil {
			break
		}
	}
	return ""
}

// readTranscriptTailIntent reads the last 16 KB of transcriptPath, extracting the latest
// checkpoint/compaction summary and recent user inputs.
func readTranscriptTailIntent(path string) string {
	if strings.TrimSpace(path) == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil || info.Size() == 0 {
		return ""
	}
	start := max(int64(0), info.Size()-transcriptTailReadBytes)
	if start > 0 {
		if _, err := f.Seek(start, io.SeekStart); err != nil {
			return ""
		}
	}
	raw, err := io.ReadAll(io.LimitReader(f, transcriptTailReadBytes))
	if err != nil || len(raw) == 0 {
		return ""
	}
	if start > 0 {
		// Discard the partial leading line after seeking mid-file.
		if nl := bytes.IndexByte(raw, '\n'); nl >= 0 {
			raw = raw[nl+1:]
		}
	}

	var checkpoints []string
	var userTexts []string
	parsedAny := false
	for _, line := range bytes.Split(raw, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var step transcriptStep
		if json.Unmarshal(trimmed, &step) != nil {
			continue
		}
		parsedAny = true
		if txt := extractCompactionStepText(step); txt != "" {
			checkpoints = append(checkpoints, txt)
			continue
		}
		if txt := extractUserStepText(step); txt != "" {
			userTexts = append(userTexts, txt)
		}
	}
	if !parsedAny {
		return opening.CleanIntentText(string(raw))
	}
	var parts []string
	if len(checkpoints) > 0 {
		parts = append(parts, checkpoints[len(checkpoints)-1])
	}
	if len(userTexts) > 0 {
		if len(userTexts) > 2 {
			userTexts = userTexts[len(userTexts)-2:]
		}
		parts = append(parts, userTexts...)
	}
	return opening.CleanIntentText(strings.Join(parts, "\n"))
}

func extractEpochIntent(env StdinEnvelope, getenv func(string) string) string {
	return opening.CleanIntentText(joinNonEmpty(
		getenv("H8S_INTENT"),
		env.Prompt,
		env.LastUserInput,
		readTranscriptTailIntent(env.transcriptPath()),
	))
}

func joinNonEmpty(parts ...string) string {
	var out []string
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			out = append(out, s)
		}
	}
	return strings.Join(out, "\n")
}

func encodeNoEscapeJSON(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func marshalAntigravityEphemeral(contextText string) ([]byte, error) {
	type step struct {
		EphemeralMessage string `json:"ephemeralMessage"`
	}
	out := struct {
		InjectSteps []step `json:"injectSteps"`
	}{
		InjectSteps: []step{{EphemeralMessage: contextText}},
	}
	return encodeNoEscapeJSON(out)
}

func marshalHostEnvelope(host, eventName, contextText string) ([]byte, error) {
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
		return encodeNoEscapeJSON(out)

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
		return encodeNoEscapeJSON(out)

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
		return encodeNoEscapeJSON(out)

	default:
		return nil, fmt.Errorf("unsupported host %q", host)
	}
}
