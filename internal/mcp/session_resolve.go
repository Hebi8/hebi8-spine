package mcp

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
)

const (
	recentBindingWindowMs     = 24 * 3600 * 1000
	recentBindingFutureSkewMs = 2 * 60 * 1000
)

type localBinding struct {
	NodeID           string
	NodeName         string
	SessionKey       string
	Host             string
	HostSessionID    string
	AmbientNativeKey string
	Cwd              string
	Scope            string
	Domain           string
	PersonaMode      string
	BoundAt          int64
	UpdatedAt        int64
}

func (b localBinding) activityTime() int64 {
	if b.UpdatedAt > b.BoundAt {
		return b.UpdatedAt
	}
	return b.BoundAt
}

func defaultParentCwd() string {
	ppid := os.Getppid()
	if ppid <= 1 {
		return ""
	}
	target, err := os.Readlink(fmt.Sprintf("/proc/%d/cwd", ppid))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(target)
}

func cleanDir(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return filepath.Clean(config.ExpandHome(p))
}

func (s *Server) canRecoverDefaultScope() bool {
	return strings.TrimSpace(s.opts.Scope) == "" &&
		strings.TrimSpace(s.getenv("H8S_SCOPE")) == "" &&
		s.scope == "workspace:general"
}

func sessionKeyHostPrefix(key string) string {
	prefix, _, ok := strings.Cut(key, ":")
	if !ok {
		return ""
	}
	return prefix
}

func (s *Server) markEstablishedNative(nativeKey string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.establishedNative = nativeKey
}

func (s *Server) clearEstablishedNative(nativeKey string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.establishedNative == nativeKey {
		s.establishedNative = ""
	}
}

func (s *Server) isEstablishedNative(nativeKey string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return nativeKey != "" && s.establishedNative == nativeKey
}

// primeNativeIdentity validates and locks in an active bound native session key at MCP server
// startup / handshake so a later nested cross-host CLI cannot displace this running server.
func (s *Server) primeNativeIdentity(nowMs int64) {
	if s.resolveExplicitServerSessionKey() != "" {
		return
	}
	nativeKey := s.resolveNativeSessionKey()
	if nativeKey == "" || s.isEstablishedNative(nativeKey) {
		return
	}
	parentCwd := ""
	if strings.TrimSpace(s.opts.Cwd) == "" && s.parentCwdFn != nil {
		parentCwd = cleanDir(s.parentCwdFn())
	}
	active, expired := loadLocalBindingState(s.paths, s.node.NodeID, nowMs)
	s.evaluateNativeSessionKey(nativeKey, active, expired, parentCwd, nowMs)
}

// resolveNativeSessionKey reads the three official native CLI session environment variables.
// If two or more are simultaneously non-empty (e.g., nested CLI shells inheriting parent env),
// it treats the signal as ambiguous and returns "".
func (s *Server) resolveNativeSessionKey() string {
	nativeEnvs := []struct {
		env    string
		prefix string
	}{
		{"CLAUDE_CODE_SESSION_ID", "claude-code:"},
		{"CODEX_THREAD_ID", "codex:"},
		{"ANTIGRAVITY_CONVERSATION_ID", "antigravity:"},
	}
	var matched string
	nonEmptyCount := 0
	for _, item := range nativeEnvs {
		if id := strings.TrimSpace(s.getenv(item.env)); id != "" {
			nonEmptyCount++
			if nonEmptyCount > 1 {
				return ""
			}
			cand := item.prefix + id
			if guard.ValidateSessionKey(cand) == nil {
				matched = cand
			}
		}
	}
	return matched
}

func (s *Server) firstNonEmptyHostSessionID() string {
	if s.cfg == nil {
		return ""
	}
	for _, name := range s.cfg.HostSessionIDEnvs {
		if v := strings.TrimSpace(s.getenv(name)); v != "" {
			return v
		}
	}
	return ""
}

// evaluateNativeSessionKey cross-checks a Priority 4 native CLI session env var against
// local session bindings so inherited parent/daemon env vars cannot mis-attribute writes
// or poison workspace scope recovery, while genuinely fresh unbound native sessions and
// already-running parent MCP servers remain valid:
//   - If nativeKey's active binding has PersonaMode == "off", forceOffBlock=true blocks writes/recovery immediately.
//   - If another active top-level session recorded AmbientNativeKey == nativeKey (at or after nativeKey's activity),
//     reject nativeKey unless this Server instance had already established nativeKey before a cross-host child started.
//   - If nativeKey has no active 24h binding and is recorded as expired (>24h old) in local hints, reject nativeKey.
//   - If nativeKey's non-general bound Scope conflicts with s.scope (when non-general), reject nativeKey.
//   - If nativeKey has an active binding in a different CWD while an active newer binding matches s.cwd/parentCwd,
//     reject nativeKey unless the newer CWD binding is a cross-host session and this Server already established nativeKey.
func (s *Server) evaluateNativeSessionKey(
	nativeKey string,
	active []localBinding,
	expiredKeys map[string]bool,
	parentCwd string,
	nowMs int64,
) (accept bool, forceOffBlock bool, bound localBinding, hasBound bool) {
	_ = nowMs
	bound, hasBound = findBindingByKey(active, nativeKey)
	if hasBound && bound.PersonaMode == "off" {
		s.clearEstablishedNative(nativeKey)
		return false, true, bound, true
	}
	if !hasBound && expiredKeys[nativeKey] {
		s.clearEstablishedNative(nativeKey)
		return false, false, localBinding{}, false
	}
	if hasBound && bound.Scope != "" && bound.Scope != "workspace:general" &&
		s.scope != "" && s.scope != "workspace:general" && s.scope != bound.Scope {
		s.clearEstablishedNative(nativeKey)
		return false, false, localBinding{}, false
	}

	nativeHostPrefix := sessionKeyHostPrefix(nativeKey)
	established := s.isEstablishedNative(nativeKey)
	for _, other := range active {
		if other.SessionKey != nativeKey && other.AmbientNativeKey == nativeKey {
			sameHost := nativeHostPrefix != "" && sessionKeyHostPrefix(other.SessionKey) == nativeHostPrefix
			if !sameHost && established {
				// Keep established parent MCP server identity when a nested cross-host CLI starts later.
				continue
			}
			if !hasBound || other.activityTime() >= bound.activityTime() {
				s.clearEstablishedNative(nativeKey)
				return false, false, localBinding{}, false
			}
		}
	}
	if hasBound && bound.Cwd != "" {
		for _, dir := range []string{s.cwd, parentCwd} {
			if dir == "" {
				continue
			}
			if bound.Cwd == dir {
				break
			}
			for _, other := range filterBindingsByCwd(active, dir) {
				if other.SessionKey == nativeKey || other.PersonaMode == "off" {
					continue
				}
				sameHost := nativeHostPrefix != "" && sessionKeyHostPrefix(other.SessionKey) == nativeHostPrefix
				if !sameHost && established {
					// Keep established parent MCP server identity even when bound.Cwd differs from MCP CWD.
					continue
				}
				if other.activityTime() > bound.activityTime() {
					s.clearEstablishedNative(nativeKey)
					return false, false, localBinding{}, false
				}
			}
		}
	}
	if hasBound {
		s.markEstablishedNative(nativeKey)
	}
	return true, false, bound, hasBound
}

// excludeNonOffBindingKey removes a rejected non-off nativeKey from downstream fallback
// candidates (Priority 5a / 5b) so a session rejected in Priority 4 cannot be reselected via CWD/scope.
func excludeNonOffBindingKey(bindings []localBinding, rejectedKey string) []localBinding {
	if rejectedKey == "" {
		return bindings
	}
	out := make([]localBinding, 0, len(bindings))
	for _, b := range bindings {
		if b.SessionKey == rejectedKey && b.PersonaMode != "off" {
			continue
		}
		out = append(out, b)
	}
	return out
}

func (s *Server) resolveExplicitServerSessionKey() string {
	if k := strings.TrimSpace(s.opts.SessionKey); k != "" && guard.ValidateSessionKey(k) == nil {
		return k
	}
	if k := strings.TrimSpace(s.getenv("H8S_SESSION_KEY")); k != "" && guard.ValidateSessionKey(k) == nil {
		return k
	}
	return ""
}

func (s *Server) resolveEffectiveWorkspaceScope(nowMs int64) string {
	if !s.canRecoverDefaultScope() {
		return s.scope
	}
	bindings, expiredKeys := loadLocalBindingState(s.paths, s.node.NodeID, nowMs)
	if len(bindings) == 0 {
		return s.scope
	}
	if explicitKey := s.resolveExplicitServerSessionKey(); explicitKey != "" {
		if b, found := findBindingByKey(bindings, explicitKey); found &&
			b.PersonaMode != "off" && b.Scope != "" && b.Scope != "workspace:general" {
			return b.Scope
		}
		return s.scope
	}
	parentCwd := ""
	if strings.TrimSpace(s.opts.Cwd) == "" && s.parentCwdFn != nil {
		parentCwd = cleanDir(s.parentCwdFn())
	}
	if nativeKey := s.resolveNativeSessionKey(); nativeKey != "" {
		accept, forceOffBlock, b, hasBound := s.evaluateNativeSessionKey(nativeKey, bindings, expiredKeys, parentCwd, nowMs)
		if forceOffBlock {
			return s.scope
		}
		if accept {
			if hasBound && b.PersonaMode != "off" && b.Scope != "" && b.Scope != "workspace:general" {
				return b.Scope
			}
			return s.scope
		}
		bindings = excludeNonOffBindingKey(bindings, nativeKey)
	}
	if hostSID := s.firstNonEmptyHostSessionID(); hostSID != "" {
		if b, found := matchBindingByHostSessionID(bindings, hostSID); found {
			if b.PersonaMode != "off" && b.Scope != "" && b.Scope != "workspace:general" {
				return b.Scope
			}
			return s.scope
		}
	}
	if b, ok := matchBindingByCwdOrScope(bindings, s.cwd, parentCwd, ""); ok {
		if b.PersonaMode != "off" && b.Scope != "" && b.Scope != "workspace:general" {
			return b.Scope
		}
	}
	return s.scope
}

func (s *Server) resolveRecordSessionAndScope(argSessionKey, reqScope string, nowMs int64) (string, string, error) {
	defaultScope := s.scope
	var sessionKey string
	explicitKey := false

	// Priority 1: explicit tool argument session_key (invalid format fails immediately).
	if argSessionKey != "" {
		if err := guard.ValidateSessionKey(argSessionKey); err != nil {
			return "", "", fmt.Errorf("invalid arguments.session_key: %w", err)
		}
		sessionKey = strings.TrimSpace(argSessionKey)
		explicitKey = true
	}

	// Priority 2: explicit CLI --session-key.
	if sessionKey == "" && s.opts.SessionKey != "" {
		if err := guard.ValidateSessionKey(s.opts.SessionKey); err != nil {
			return "", "", fmt.Errorf("invalid --session-key: %w", err)
		}
		sessionKey = strings.TrimSpace(s.opts.SessionKey)
		explicitKey = true
	}

	// Priority 3: H8S_SESSION_KEY env var (invalid format fails immediately).
	if sessionKey == "" {
		if envKey := s.getenv("H8S_SESSION_KEY"); envKey != "" {
			if err := guard.ValidateSessionKey(envKey); err != nil {
				return "", "", fmt.Errorf("invalid H8S_SESSION_KEY: %w", err)
			}
			sessionKey = strings.TrimSpace(envKey)
			explicitKey = true
		}
	}

	var (
		bindingsLoaded bool
		bindings       []localBinding
		expiredKeys    map[string]bool
	)
	getBindings := func() ([]localBinding, map[string]bool) {
		if !bindingsLoaded {
			bindingsLoaded = true
			bindings, expiredKeys = loadLocalBindingState(s.paths, s.node.NodeID, nowMs)
		}
		return bindings, expiredKeys
	}

	wantRecoverScope := strings.TrimSpace(reqScope) == "" && s.canRecoverDefaultScope()

	// When session_key was explicitly supplied (Priority 1/2/3), enforce privacy-off hard-blocking
	// on that session's active binding and only recover scope from its own non-off binding;
	// never borrow scope from another host_session_id.
	if explicitKey {
		active, _ := getBindings()
		if b, found := findBindingByKey(active, sessionKey); found {
			if b.PersonaMode == "off" {
				return "mcp:default", defaultScope, nil
			}
			if wantRecoverScope && b.Scope != "" && b.Scope != "workspace:general" {
				defaultScope = b.Scope
			}
		}
		return sessionKey, defaultScope, nil
	}

	parentCwd := ""
	if strings.TrimSpace(s.opts.Cwd) == "" && s.parentCwdFn != nil {
		parentCwd = cleanDir(s.parentCwdFn())
	}

	rejectedNativeKey := ""
	// Priority 4: official native CLI session environment variables (validated against leaked/off/stale state).
	if nativeKey := s.resolveNativeSessionKey(); nativeKey != "" {
		active, expired := getBindings()
		accept, forceOffBlock, b, hasBound := s.evaluateNativeSessionKey(nativeKey, active, expired, parentCwd, nowMs)
		if forceOffBlock {
			return "mcp:default", defaultScope, nil
		}
		if accept {
			if wantRecoverScope && hasBound &&
				b.PersonaMode != "off" && b.Scope != "" && b.Scope != "workspace:general" {
				defaultScope = b.Scope
			}
			return nativeKey, defaultScope, nil
		}
		rejectedNativeKey = nativeKey
	}

	active, _ := getBindings()
	if rejectedNativeKey != "" {
		active = excludeNonOffBindingKey(active, rejectedNativeKey)
	}

	// Priority 5a: exact match via cfg.HostSessionIDEnvs.
	if hostSID := s.firstNonEmptyHostSessionID(); hostSID != "" {
		if b, found := matchBindingByHostSessionID(active, hostSID); found {
			if b.PersonaMode == "off" {
				// Current host session was explicitly switched to off: never adopt it,
				// never recover its scope, and never fall through to step 5b guessing.
				return "mcp:default", defaultScope, nil
			}
			if wantRecoverScope && b.Scope != "" && b.Scope != "workspace:general" {
				defaultScope = b.Scope
			}
			return b.SessionKey, defaultScope, nil
		}
	}

	// Priority 5b: unambiguous same-node recent binding by cwd -> parent cwd -> non-general scope.
	effectiveScope := strings.TrimSpace(reqScope)
	if effectiveScope == "" {
		effectiveScope = defaultScope
	}
	if b, ok := matchBindingByCwdOrScope(active, s.cwd, parentCwd, effectiveScope); ok {
		if wantRecoverScope && b.PersonaMode != "off" && b.Scope != "" && b.Scope != "workspace:general" {
			defaultScope = b.Scope
		}
		return b.SessionKey, defaultScope, nil
	}

	// Priority 6: placeholder pending Stage 0 unique cross-candidate back-binding.
	return "mcp:default", defaultScope, nil
}

// hasActiveWorkspaceCwd checks whether targetCwd matches at least one active non-off local
// session hint so NewServer can adopt parent process cwd when launched from a plugin directory
// without prematurely pinning another session's scope onto s.scope.
func hasActiveWorkspaceCwd(paths config.Paths, nodeID, targetCwd string, nowMs int64) bool {
	if targetCwd == "" {
		return false
	}
	for _, b := range loadActiveLocalBindings(paths, nodeID, nowMs) {
		if b.PersonaMode != "off" && b.Cwd != "" && b.Cwd == targetCwd {
			return true
		}
	}
	return false
}

// loadActiveLocalBindings returns active [now-24h, now+2m] local session hints for nodeID.
func loadActiveLocalBindings(paths config.Paths, nodeID string, nowMs int64) []localBinding {
	active, _ := loadLocalBindingState(paths, nodeID, nowMs)
	return active
}

// loadLocalBindingState aggregates session hints for nodeID strictly from local hot-path
// artifacts: outbox.jsonl (KindSessionBind) and $H8S_CACHE_DIR/recent_sessions.json.
// Entries within [now-24h, now+2m] are returned in active (preserving persona_mode=="off"),
// while entries older than 24h are recorded in expiredKeys so inherited daemon env vars can be rejected.
func loadLocalBindingState(paths config.Paths, nodeID string, nowMs int64) ([]localBinding, map[string]bool) {
	nodeID = strings.TrimSpace(nodeID)
	if nodeID == "" {
		return nil, nil
	}
	byKey := make(map[string]localBinding)

	// Source 1: local outbox.jsonl session_bind ops.
	if paths.OutboxFile() != "" {
		if ops, err := outbox.ReadAll(paths.OutboxFile()); err == nil {
			for _, op := range ops {
				if op.Kind != outbox.KindSessionBind {
					continue
				}
				var p outbox.SessionBindPayload
				if json.Unmarshal(op.Payload, &p) != nil {
					continue
				}
				bNodeID := strings.TrimSpace(p.NodeID)
				if bNodeID == "" {
					bNodeID = strings.TrimSpace(op.NodeID)
				}
				if bNodeID != nodeID {
					continue
				}
				bSessKey := strings.TrimSpace(p.SessionKey)
				if bSessKey == "" {
					bSessKey = strings.TrimSpace(op.SessionKey)
				}
				ts := p.BoundAt
				if ts <= 0 {
					ts = op.CreatedAt
				}
				mergeLocalBinding(byKey, localBinding{
					NodeID:        bNodeID,
					NodeName:      p.NodeName,
					SessionKey:    bSessKey,
					Host:          p.Host,
					HostSessionID: p.HostSessionID,
					Scope:         p.Scope,
					Domain:        p.Domain,
					PersonaMode:   p.PersonaMode,
					BoundAt:       ts,
					UpdatedAt:     ts,
				})
			}
		}
	}

	// Source 2: local transient cache recent_sessions.json.
	if paths.CacheDir != "" {
		if recent, err := outbox.ReadRecentSessions(paths.RecentSessionsFile()); err == nil {
			for _, r := range recent {
				if strings.TrimSpace(r.NodeID) != nodeID {
					continue
				}
				mergeLocalBinding(byKey, localBinding{
					NodeID:           r.NodeID,
					NodeName:         r.NodeName,
					SessionKey:       r.SessionKey,
					Host:             r.Host,
					HostSessionID:    r.HostSessionID,
					AmbientNativeKey: r.AmbientNativeKey,
					Cwd:              r.Cwd,
					Scope:            r.Scope,
					Domain:           r.Domain,
					PersonaMode:      r.PersonaMode,
					BoundAt:          r.BoundAt,
					UpdatedAt:        r.UpdatedAt,
				})
			}
		}
	}

	minTS := nowMs - recentBindingWindowMs
	maxTS := nowMs + recentBindingFutureSkewMs
	active := make([]localBinding, 0, len(byKey))
	expiredKeys := make(map[string]bool)
	for _, b := range byKey {
		if b.SessionKey == "mcp:default" || guard.ValidateSessionKey(b.SessionKey) != nil {
			continue
		}
		ts := b.activityTime()
		if ts < minTS {
			expiredKeys[b.SessionKey] = true
			continue
		}
		if ts > maxTS {
			continue
		}
		active = append(active, b)
	}
	return active, expiredKeys
}

func mergeLocalBinding(byKey map[string]localBinding, cand localBinding) {
	cand.NodeID = strings.TrimSpace(cand.NodeID)
	cand.NodeName = strings.TrimSpace(cand.NodeName)
	cand.SessionKey = strings.TrimSpace(cand.SessionKey)
	cand.Host = strings.TrimSpace(cand.Host)
	cand.HostSessionID = strings.TrimSpace(cand.HostSessionID)
	cand.AmbientNativeKey = strings.TrimSpace(cand.AmbientNativeKey)
	cand.Cwd = cleanDir(cand.Cwd)
	cand.Scope = strings.TrimSpace(cand.Scope)
	cand.Domain = strings.TrimSpace(cand.Domain)
	cand.PersonaMode = strings.ToLower(strings.TrimSpace(cand.PersonaMode))
	if cand.SessionKey == "" {
		return
	}

	cur, exists := byKey[cand.SessionKey]
	if !exists {
		byKey[cand.SessionKey] = cand
		return
	}
	candTS := cand.activityTime()
	curTS := cur.activityTime()
	switch {
	case candTS > curTS:
		if cur.BoundAt > 0 && (cand.BoundAt <= 0 || cur.BoundAt < cand.BoundAt) {
			cand.BoundAt = cur.BoundAt
		}
		if cand.Cwd == "" {
			cand.Cwd = cur.Cwd
		}
		if cand.HostSessionID == "" {
			cand.HostSessionID = cur.HostSessionID
		}
		if cand.AmbientNativeKey == "" {
			cand.AmbientNativeKey = cur.AmbientNativeKey
		}
		if cand.NodeName == "" {
			cand.NodeName = cur.NodeName
		}
		if cand.Host == "" {
			cand.Host = cur.Host
		}
		if cand.Scope == "" {
			cand.Scope = cur.Scope
		}
		if cand.Domain == "" {
			cand.Domain = cur.Domain
		}
		byKey[cand.SessionKey] = cand
	case candTS == curTS:
		if cand.PersonaMode == "off" {
			cur.PersonaMode = "off"
		}
		if cur.Cwd == "" {
			cur.Cwd = cand.Cwd
		}
		if cur.HostSessionID == "" {
			cur.HostSessionID = cand.HostSessionID
		}
		if cur.AmbientNativeKey == "" {
			cur.AmbientNativeKey = cand.AmbientNativeKey
		}
		if (cur.Scope == "" || cur.Scope == "workspace:general") && cand.Scope != "" {
			cur.Scope = cand.Scope
		}
		if cur.Domain == "" {
			cur.Domain = cand.Domain
		}
		if cur.Host == "" {
			cur.Host = cand.Host
		}
		if cur.NodeName == "" {
			cur.NodeName = cand.NodeName
		}
		if cand.UpdatedAt > cur.UpdatedAt {
			cur.UpdatedAt = cand.UpdatedAt
		}
		if cand.BoundAt > 0 && (cur.BoundAt <= 0 || cand.BoundAt < cur.BoundAt) {
			cur.BoundAt = cand.BoundAt
		}
		byKey[cand.SessionKey] = cur
	default:
		if cand.BoundAt > 0 && (cur.BoundAt <= 0 || cand.BoundAt < cur.BoundAt) {
			cur.BoundAt = cand.BoundAt
		}
		if cur.Cwd == "" && cand.Cwd != "" {
			cur.Cwd = cand.Cwd
		}
		if cur.AmbientNativeKey == "" && cand.AmbientNativeKey != "" {
			cur.AmbientNativeKey = cand.AmbientNativeKey
		}
		byKey[cand.SessionKey] = cur
	}
}

func findBindingByKey(bindings []localBinding, sessionKey string) (localBinding, bool) {
	for _, b := range bindings {
		if b.SessionKey == sessionKey {
			return b, true
		}
	}
	return localBinding{}, false
}

// matchBindingByHostSessionID selects the binding for hostSID:
//  1. If the most recent binding for hostSID (with "off" winning ties) is "off", return it immediately
//     to preserve privacy-off blocking semantics.
//  2. Otherwise, pick the most recent "interactive" binding so generation rotations (gen1 -> gen2)
//     advance while later-started subagent workers sharing host_session_id cannot hijack the main session.
//  3. Only if no "interactive" binding exists for hostSID, fall back to the most recent non-"off" binding.
func matchBindingByHostSessionID(bindings []localBinding, hostSID string) (localBinding, bool) {
	var (
		latest          localBinding
		foundLatest     bool
		bestInteractive localBinding
		foundInter      bool
		bestNonOff      localBinding
		foundNonOff     bool
	)
	for _, b := range bindings {
		if b.HostSessionID != hostSID {
			continue
		}
		if !foundLatest || betterHostBinding(b, latest) {
			latest = b
			foundLatest = true
		}
		switch b.PersonaMode {
		case "off":
			continue
		case "interactive":
			if !foundInter || newerBinding(b, bestInteractive) {
				bestInteractive = b
				foundInter = true
			}
		default:
			if !foundNonOff || newerBinding(b, bestNonOff) {
				bestNonOff = b
				foundNonOff = true
			}
		}
	}
	if !foundLatest {
		return localBinding{}, false
	}
	if latest.PersonaMode == "off" {
		return latest, true
	}
	if foundInter {
		return bestInteractive, true
	}
	if foundNonOff {
		return bestNonOff, true
	}
	return localBinding{}, false
}

func newerBinding(a, b localBinding) bool {
	ta, tb := a.activityTime(), b.activityTime()
	if ta != tb {
		return ta > tb
	}
	return a.SessionKey < b.SessionKey
}

// betterHostBinding ranks by latest updated_at/bound_at first; at identical timestamps,
// "off" wins defensively so privacy-off transitions are never masked, then "interactive".
func betterHostBinding(a, b localBinding) bool {
	ta, tb := a.activityTime(), b.activityTime()
	if ta != tb {
		return ta > tb
	}
	aOff, bOff := a.PersonaMode == "off", b.PersonaMode == "off"
	if aOff != bOff {
		return aOff
	}
	ai, bi := a.PersonaMode == "interactive", b.PersonaMode == "interactive"
	if ai != bi {
		return ai
	}
	return a.SessionKey < b.SessionKey
}

type tierMatchOutcome int

const (
	tierNoMatch tierMatchOutcome = iota
	tierUniqueMatch
	tierAmbiguousOrOff
)

func matchBindingByCwdOrScope(bindings []localBinding, serverCwd, parentCwd, effectiveScope string) (localBinding, bool) {
	if serverCwd != "" {
		b, outcome := pickUniqueTierBinding(filterBindingsByCwd(bindings, serverCwd))
		if outcome == tierUniqueMatch {
			return b, true
		}
		if outcome == tierAmbiguousOrOff {
			return localBinding{}, false
		}
	}
	if parentCwd != "" && parentCwd != serverCwd {
		b, outcome := pickUniqueTierBinding(filterBindingsByCwd(bindings, parentCwd))
		if outcome == tierUniqueMatch {
			return b, true
		}
		if outcome == tierAmbiguousOrOff {
			return localBinding{}, false
		}
	}
	if effectiveScope != "" && effectiveScope != "workspace:general" {
		b, outcome := pickUniqueTierBinding(filterBindingsByScope(bindings, effectiveScope))
		if outcome == tierUniqueMatch {
			return b, true
		}
	}
	return localBinding{}, false
}

func filterBindingsByCwd(bindings []localBinding, targetCwd string) []localBinding {
	var out []localBinding
	for _, b := range bindings {
		if b.Cwd != "" && b.Cwd == targetCwd {
			out = append(out, b)
		}
	}
	return out
}

func filterBindingsByScope(bindings []localBinding, targetScope string) []localBinding {
	var out []localBinding
	for _, b := range bindings {
		if b.Scope == targetScope {
			out = append(out, b)
		}
	}
	return out
}

// pickUniqueTierBinding selects a binding only when unambiguous and free of active "off" sessions:
// - Any active persona_mode=="off" in the tier blocks guessing (falls back to mcp:default).
// - Exactly 1 interactive session wins (tolerating concurrent subagent workers in the same dir).
// - Multiple concurrent interactive sessions are ambiguous (falls back to mcp:default).
// - With 0 interactive sessions, exactly 1 worker wins; multiple workers are ambiguous.
func pickUniqueTierBinding(matched []localBinding) (localBinding, tierMatchOutcome) {
	if len(matched) == 0 {
		return localBinding{}, tierNoMatch
	}
	var (
		interactiveCount int
		workerCount      int
		onlyInteractive  localBinding
		onlyWorker       localBinding
	)
	for _, b := range matched {
		switch b.PersonaMode {
		case "off":
			return localBinding{}, tierAmbiguousOrOff
		case "interactive":
			interactiveCount++
			onlyInteractive = b
		default:
			workerCount++
			onlyWorker = b
		}
	}
	if interactiveCount == 1 {
		return onlyInteractive, tierUniqueMatch
	}
	if interactiveCount > 1 {
		return localBinding{}, tierAmbiguousOrOff
	}
	if workerCount == 1 {
		return onlyWorker, tierUniqueMatch
	}
	return localBinding{}, tierAmbiguousOrOff
}
