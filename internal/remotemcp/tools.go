package remotemcp

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/pkg/opening"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

var readOnly = map[string]bool{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false}

func (s *server) snapshotTools() []map[string]any {
	domains := []string{"all"}
	if s.cfg != nil {
		domains = append(domains, s.cfg.Domains...)
	}
	enumJSON, _ := json.Marshal(domains)
	return []map[string]any{
		{"name": "h8s_open", "description": bootstrap + " Read the current opening for a scope from the authorized snapshot.",
			"annotations": readOnly,
			"inputSchema": json.RawMessage(`{"type":"object","properties":{
				"scope":{"type":"string"},
				"domain":{"type":"string","enum":` + string(enumJSON) + `},
				"mode":{"type":"string","enum":["interactive","worker"]},
				"tier":{"type":"string","enum":["full","static","delta"],"description":"Defaults to delta for a matching scope and visible domain set marked synced, otherwise full."},
				"include_static":{"type":"boolean","description":"Set true to force the full opening, overriding tier."}
			}}`)},
		{"name": "h8s_recall", "description": "Search snapshot rules, open works, trunk, marks, notes and pending proposals in the authorized domains.",
			"annotations": readOnly,
			"inputSchema": json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"scope":{"type":"string"},"domain":{"type":"string","enum":` + string(enumJSON) + `},"include_retracted":{"type":"boolean"},"include_superseded":{"type":"boolean"}}}`)},
	}
}

type arguments struct {
	Scope             string `json:"scope"`
	Domain            string `json:"domain"`
	Mode              string `json:"mode"`
	Tier              string `json:"tier"`
	IncludeStatic     bool   `json:"include_static"`
	Query             string `json:"query"`
	IncludeRetracted  bool   `json:"include_retracted"`
	IncludeSuperseded bool   `json:"include_superseded"`
}

var (
	unavailable        = errors.New("snapshot unavailable")
	invalidTool        = errors.New("unknown tool or invalid arguments")
	unauthorizedDomain = errors.New("domain not authorized")
)

func (s *server) call(ctx context.Context, bound, name string, raw json.RawMessage) (any, error) {
	switch name {
	case "h8s_open", "h8s_recall":
		var args arguments
		if len(raw) > 0 && json.Unmarshal(raw, &args) != nil {
			return nil, invalidTool
		}
		return s.callSnapshot(ctx, bound, name, args)
	case "h8c_sessions", "h8c_search", "h8c_show":
		if s.h8c == nil {
			return nil, invalidTool
		}
		// Raw sessions have no domain tags. Check the grant before parsing
		// any arguments or contacting h8c, even for a cached tool list.
		if bound != "all" {
			return nil, unauthorizedDomain
		}
		return s.callH8C(ctx, name, raw)
	default:
		return nil, invalidTool
	}
}

func (s *server) callSnapshot(ctx context.Context, bound, name string, args arguments) (any, error) {
	// "all" means all domains permitted by this grant and scope. Never pass
	// the literal "all" through to Recall, where it overrides visibility.
	domain := args.Domain
	if domain == "all" {
		domain = ""
	}
	if bound != "all" {
		if domain != "" && domain != bound {
			return nil, unauthorizedDomain
		}
		domain = bound
	}
	scope := strings.TrimSpace(args.Scope)
	if name == "h8s_open" && scope == "" {
		scope = "workspace:general"
	}
	if domain != "" && !s.cfg.IsDomainVisible(scope, domain) {
		return nil, errors.New("domain not visible in this scope")
	}
	if name == "h8s_recall" {
		res, err := s.reader.Recall(ctx, spine.RecallRequest{
			Query: args.Query, Scope: scope, Domain: domain, IncludeRetracted: args.IncludeRetracted, IncludeSuperseded: args.IncludeSuperseded,
		})
		if err != nil {
			return nil, unavailable
		}
		if bound != "all" {
			res.Marks = []spine.Mark{}
		}
		return res, nil
	}
	if args.Mode != "" && args.Mode != "interactive" && args.Mode != "worker" {
		return nil, errors.New("invalid opening mode")
	}
	if !opening.ValidTier(args.Tier) {
		return nil, errors.New("invalid opening tier")
	}
	if args.IncludeStatic {
		args.Tier = opening.TierFull
	}
	cfg := *s.cfg
	if domain != "" {
		cfg.ScopeVisibility = map[string][]string{scope: {domain}}
	}
	domain, err := cfg.ResolveDomain(scope, domain)
	if err != nil {
		return nil, errors.New("invalid opening domain")
	}
	now := time.Now()
	st, err := s.reader.LoadOpeningState(ctx, now.UnixMilli(), scope)
	if err != nil {
		return nil, unavailable
	}
	// Core files and marks have no domain tags. Only an unrestricted grant
	// can authorize their contents.
	if bound != "all" {
		st.CoreFiles = nil
		st.Marks = nil
	}
	opts := opening.Options{Mode: args.Mode, Tier: args.Tier, Scope: scope, Domain: domain, NodeName: "snapshot", Now: now}
	opts.LoadStaticSync(s.snapshotPath, st)
	return opening.Render(&cfg, st, opts), nil
}
