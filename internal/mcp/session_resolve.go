package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/host"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/record"
)

const recentBindingWindowMs = 24 * 3600 * 1000

var errOff = errors.New("session is off")
var errUnbound = errors.New("caller is not bound to a session")

type caller struct {
	outbox.Caller
	key     string
	canRead bool
}

// localBindings never opens the compiler's database. The outbox survives an
// interrupted Hook, and the local cache survives outbox reconciliation.
func (s *Server) localBindings() (map[string]outbox.RecentSession, error) {
	ops, err := outbox.ReadAll(s.paths.OutboxFile())
	if err != nil {
		return nil, err
	}
	recent, err := outbox.ReadRecentSessions(s.paths.RecentSessionsFile())
	if err != nil {
		return nil, err
	}
	entries := make(map[string]outbox.RecentSession)
	add := func(b outbox.RecentSession) {
		if b.NodeID != s.node.NodeID || b.SessionKey == "mcp:default" || guard.ValidateSessionKey(b.SessionKey) != nil {
			return
		}
		b.UpdatedAt = max(b.BoundAt, b.UpdatedAt)
		old, ok := entries[b.SessionKey]
		if !ok || b.UpdatedAt > old.UpdatedAt || b.UpdatedAt == old.UpdatedAt && (b.PersonaMode == "off" || old.PersonaMode != "off") {
			entries[b.SessionKey] = b
		}
	}
	for _, op := range ops {
		if op.Origin != outbox.OriginHook || op.Kind != outbox.KindSessionBind {
			continue
		}
		var p outbox.SessionBindPayload
		if json.Unmarshal(op.Payload, &p) == nil {
			add(outbox.RecentSession{Generation: p.Generation, NodeID: p.NodeID, SessionKey: p.SessionKey, HostSessionID: p.HostSessionID,
				Scope: p.Scope, Domain: p.Domain, PersonaMode: p.PersonaMode, BoundAt: p.BoundAt})
		}
	}
	for _, b := range recent {
		add(b)
	}
	return entries, nil
}

// selectBinding uses equality of launch signals, never relative recency, cwd,
// argument scope or another session's native environment. Host IDs describe a
// logical session across generations. Instance IDs distinguish parallel launches.
func (s *Server) selectBinding(entries map[string]outbox.RecentSession, sig host.Signals, mode string) (outbox.RecentSession, error) {
	if k := strings.TrimSpace(s.opts.SessionKey); k != "" {
		if err := guard.ValidateSessionKey(k); err != nil {
			return outbox.RecentSession{}, err
		}
		return entries[k], nil
	}
	envKey := strings.TrimSpace(s.getenv("H8S_SESSION_KEY"))
	if envKey != "" && sig.InstanceID == "" && sig.SessionID == "" {
		if err := guard.ValidateSessionKey(envKey); err != nil {
			return outbox.RecentSession{}, err
		}
		if entries[sig.NativeKey].PersonaMode == "off" {
			return entries[sig.NativeKey], nil
		}
		sig.NativeKey = envKey
	}
	if sig.InstanceID == "" && sig.SessionID == "" {
		// For adapters without a launcher signal the native ID must be corroborated
		// by Hook stdin. An inherited ID observed in a different Hook is ambiguous.
		if off := entries[sig.NativeKey]; off.PersonaMode == "off" {
			return off, nil
		}
		for _, b := range entries {
			if b.AmbientNativeKey != "" && b.AmbientNativeKey == sig.NativeKey {
				if b.PersonaMode == "off" {
					return b, nil
				}
				return outbox.RecentSession{}, nil
			}
		}
		b := entries[sig.NativeKey]
		if !b.NativeConfirmed || b.InstanceID != "" || b.HostSessionID != "" {
			return outbox.RecentSession{}, nil
		}
		return b, nil
	}
	// A host may pass its logical session ID to the Hook only. The
	// launcher is still an exact join, but only when it has a single
	// live binding and the other signals do not contradict that binding.
	var main, worker []outbox.RecentSession
	var partial outbox.RecentSession
	var instanceCount int
	var inherited bool
	for _, b := range entries {
		if b.InstanceID != sig.InstanceID || b.ReplacedBy != "" {
			continue
		}
		instanceCount++
		if b.HostSessionID != sig.SessionID {
			if sig.InstanceID != "" && (sig.SessionID == "" || b.HostSessionID == "") {
				if b.PersonaMode == "off" {
					return b, nil
				}
				partial = b
			}
			continue
		}
		if b.AmbientNativeKey != "" && b.AmbientNativeKey == sig.NativeKey {
			inherited = true
		}
		switch b.PersonaMode {
		case "off":
			return b, nil
		case "interactive":
			main = append(main, b)
		case "worker":
			worker = append(worker, b)
		}
	}
	if partial.SessionKey != "" && (sig.SessionID == "" || len(main)+len(worker) == 0) {
		if instanceCount != 1 || sig.NativeKey != "" && sig.NativeKey != partial.SessionKey ||
			envKey != "" && envKey != partial.SessionKey || sig.Ambiguous ||
			(mode == "worker") != (partial.PersonaMode == "worker") {
			return outbox.RecentSession{}, nil
		}
		return partial, nil
	}
	native := entries[sig.NativeKey]
	sameInstance := native.InstanceID == sig.InstanceID && native.HostSessionID == sig.SessionID
	if sameInstance && native.NativeConfirmed && native.ReplacedBy == "" && inherited && mode == "" {
		// Two Hook contexts observed the same native ID. Do not promote an
		// ambiguous worker to the main session just because there is one main.
		return outbox.RecentSession{}, nil
	}
	candidates := main
	if mode == "worker" || len(main) == 0 || sameInstance && native.NativeConfirmed && native.PersonaMode == "worker" {
		candidates = worker
	}
	if len(candidates) == 1 {
		return candidates[0], nil
	}
	// Some hosts multiplex native sessions under one process.
	for _, b := range candidates {
		if !inherited && b.SessionKey == sig.NativeKey && b.NativeConfirmed {
			return b, nil
		}
	}
	if native.PersonaMode == "off" {
		return native, nil
	}
	if b := entries[envKey]; b.PersonaMode == "off" {
		return b, nil
	}
	// Dead-process CLI resume recovery: when the current launcher process has no
	// conflicting binding of its own, allow re-adopting a confirmed native session
	// whose previous process-based launcher has exited and was never observed as an
	// ambient leaked variable on another session.
	if sig.InstanceID != "" && instanceCount == 0 && sig.NativeKey != "" && !sig.Ambiguous &&
		(envKey == "" || envKey == sig.NativeKey) &&
		native.SessionKey == sig.NativeKey && native.NativeConfirmed &&
		native.PersonaMode != "off" && native.ReplacedBy == "" &&
		(sig.SessionID == "" || native.HostSessionID == "" || sig.SessionID == native.HostSessionID) &&
		(mode == "" || (mode == "worker") == (native.PersonaMode == "worker")) &&
		strings.HasPrefix(native.InstanceID, "process:") && !host.LauncherAlive(native.InstanceID) {
		ambientLeaked := false
		for _, b := range entries {
			if b.AmbientNativeKey == sig.NativeKey {
				ambientLeaked = true
				break
			}
		}
		if !ambientLeaked {
			return native, nil
		}
	}
	return outbox.RecentSession{}, nil
}

// Capture only the ceiling of a live, matching launcher. Native variables
// alone never establish an identity or grant at startup. Resolving lazily on
// each tool call also handles an MCP server started before its Hook.
func (s *Server) captureLaunchLimit() {
	sig := host.Identify(s.cfg, s.getenv, s.opts.LauncherID)
	if sig.InstanceID == "" {
		return
	}
	entries, err := s.localBindings()
	if err != nil {
		return
	}
	sig.NativeKey = ""
	b, err := s.selectBinding(entries, sig, strings.ToLower(strings.TrimSpace(s.getenv("H8S_MODE"))))
	if err != nil || b.SessionKey == "" || b.InstanceID != sig.InstanceID {
		return
	}
	if b.PersonaMode == "off" {
		s.closed = &b
		return
	}
	if b.Scope != "" {
		s.ceiling = s.cfg.VisibleDomains(b.Scope)
	}
}

// resolveCaller is the only authority for both tools. A handshake has no
// identity side effects. An established connection can only get narrower.
func (s *Server) resolveCaller(nowMs int64) (caller, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var c caller
	mode := strings.ToLower(strings.TrimSpace(s.getenv("H8S_MODE")))
	if mode == "off" {
		return c, errOff
	}
	entries, err := s.localBindings()
	if err != nil {
		return c, err
	}
	if prev := entries[s.pinned]; prev.PersonaMode == "off" {
		s.closed = &prev
		return c, errOff
	}
	sig := host.Identify(s.cfg, s.getenv, s.opts.LauncherID)
	b, err := s.selectBinding(entries, sig, mode)
	if err != nil {
		return c, err
	}
	if b.PersonaMode == "off" {
		s.closed = &b
		return c, errOff
	}
	if b.SessionKey != "" && (b.UpdatedAt < nowMs-recentBindingWindowMs || b.UpdatedAt > nowMs+120000) {
		b = outbox.RecentSession{}
	}
	if closed := s.closed; closed != nil {
		// Dropping a cache entry cannot reopen an explicitly closed caller.
		if b.SessionKey != closed.SessionKey || b.Generation <= closed.Generation ||
			b.InstanceID != closed.InstanceID || b.HostSessionID != closed.HostSessionID {
			return c, errOff
		}
		s.closed = nil
	}
	if s.pinned != "" && b.SessionKey != s.pinned {
		// Losing the previous generation is not proof of rotation.
		prev := entries[s.pinned]
		if b.SessionKey == "" || prev.ReplacedBy != b.SessionKey || prev.HostSessionID == "" ||
			prev.HostSessionID != b.HostSessionID || prev.InstanceID != b.InstanceID {
			return c, errUnbound
		}
	}
	scope, domain := strings.TrimSpace(s.opts.Scope), strings.TrimSpace(s.opts.Domain)
	launchScope := strings.TrimSpace(s.getenv("H8S_SCOPE"))
	launchDomain := strings.TrimSpace(s.getenv("H8S_DOMAIN"))
	narrowVisible := func(targetScope string) []string {
		return slices.DeleteFunc(s.cfg.VisibleDomains(targetScope), func(d string) bool {
			return scope != "" && !s.cfg.IsDomainVisible(scope, d) ||
				s.cwdScope != "" && !s.cfg.IsDomainVisible(s.cwdScope, d) ||
				launchScope != "" && !s.cfg.IsDomainVisible(launchScope, d) ||
				domain != "" && domain != d || launchDomain != "" && launchDomain != d ||
				s.ceiling != nil && !slices.Contains(s.ceiling, d)
		})
	}

	c.key = "mcp:default"
	c.Scope = scope
	c.Domain = domain
	c.PersonaMode = mode
	migrated := b.SessionKey != "" && s.opts.SessionKey == "" && sig.InstanceID != "" && b.InstanceID != sig.InstanceID
	if migrated {
		if s.pinnedHostID != "" && s.pinnedHostID != b.HostSessionID {
			return c, errUnbound
		}
		if b.Scope == "" || !s.cfg.IsDomainVisible(b.Scope, b.Domain) {
			return c, errUnbound
		}
		if len(narrowVisible(b.Scope)) == 0 {
			return c, fmt.Errorf("no visible domains for this caller")
		}
		if s.paths.CacheDir == "" {
			b = outbox.RecentSession{}
		} else {
			claimed := b
			claimed.InstanceID = sig.InstanceID
			claimed.UpdatedAt = max(nowMs, b.UpdatedAt)
			ok, cerr := outbox.ClaimRecentSession(s.paths.RecentSessionsLock(), s.paths.RecentSessionsFile(), b, claimed)
			if cerr != nil {
				return c, cerr
			}
			if !ok {
				if s.pinned != "" {
					return c, errUnbound
				}
				b = outbox.RecentSession{}
			} else {
				b = claimed
			}
		}
	}
	if b.SessionKey != "" {
		if s.pinnedHostID != "" && s.pinnedHostID != b.HostSessionID {
			return c, errUnbound
		}
		if b.Scope == "" || !s.cfg.IsDomainVisible(b.Scope, b.Domain) {
			return c, errUnbound
		}
		c.key = b.SessionKey
		c.HookBound = true
		c.Generation = b.Generation
		c.Scope = b.Scope
		c.Domain = b.Domain
		c.PersonaMode = b.PersonaMode
		s.pinned = c.key
		s.pinnedHostID = b.HostSessionID
	} else if s.opts.SessionKey != "" && scope != "" && s.pinned == "" && entries[s.opts.SessionKey].SessionKey == "" {
		// Explicit startup flags are an operator-provided binding, unlike tool input.
		c.key = strings.TrimSpace(s.opts.SessionKey)
		c.Domain, err = s.cfg.ResolveDomain(scope, domain)
		if err != nil {
			return c, err
		}
		if c.PersonaMode == "" {
			c.PersonaMode = "interactive"
		}
	}
	if mode == "worker" {
		c.PersonaMode = "worker"
	}
	if domain != "" {
		c.Domain = domain
	}
	// Only operator flags may grant reads before the Hook. Ambient restrictions
	// can narrow a grant, never supply an otherwise missing one.
	c.canRead = c.key != "mcp:default" || scope != "" || domain != ""
	c.VisibleDomains = narrowVisible(c.Scope)
	s.ceiling = c.VisibleDomains
	if len(c.VisibleDomains) == 0 {
		return c, fmt.Errorf("no visible domains for this caller")
	}
	if b.SessionKey != "" && s.paths.CacheDir != "" && !migrated && nowMs-b.UpdatedAt >= 60_000 {
		refreshed := b
		refreshed.UpdatedAt = max(nowMs, b.UpdatedAt)
		_ = outbox.UpsertRecentSession(s.paths.RecentSessionsLock(), s.paths.RecentSessionsFile(), refreshed)
	}
	return c, nil
}

func (c caller) prepareRecord(s *Server, req *record.Request, argKey string) error {
	if argKey != "" {
		if err := guard.ValidateSessionKey(argKey); err != nil {
			return err
		}
		if strings.TrimSpace(argKey) != c.key {
			return fmt.Errorf("session_key does not match the caller")
		}
	}
	req.Actor = "agent"
	if c.PersonaMode == "worker" {
		req.Actor = "worker"
		if req.Action != outbox.KindHandoff {
			return fmt.Errorf("worker cannot authorize this action")
		}
	}
	req.Scope = strings.TrimSpace(req.Scope)
	if req.Scope == "" {
		req.Scope = strings.TrimSpace(s.opts.Scope)
	}
	req.Domain = strings.TrimSpace(req.Domain)
	req.ScopeInferred = req.Scope == ""
	req.DomainInferred = req.Domain == "" && strings.TrimSpace(s.opts.Domain) == ""
	if req.ScopeInferred {
		req.Scope = c.Scope
	}
	if req.Domain == "" {
		req.Domain = c.Domain
	}
	if req.Domain != "" {
		if c.VisibleDomains != nil && !slices.Contains(c.VisibleDomains, req.Domain) {
			return fmt.Errorf("domain not visible to this caller")
		}
		if req.Scope != "" && !s.cfg.IsDomainVisible(req.Scope, req.Domain) {
			return fmt.Errorf("domain not visible in target scope")
		}
		if req.Action == outbox.KindRule && strings.TrimSpace(req.ScopeFilter) != "" && req.ScopeFilter != "*" && !s.cfg.IsDomainVisible(strings.TrimSpace(req.ScopeFilter), req.Domain) {
			return fmt.Errorf("domain not visible in rule scope")
		}
	}
	req.SessionKey = c.key
	req.Caller = &c.Caller
	return nil
}
