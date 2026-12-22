package web

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/record"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/syncer"
	"github.com/Hebi8/hebi8-spine/pkg/opening"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

func reply(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(v)
}

// maybeSpawnRemoteSync triggers detached `h8s sync --quiet` strictly on remote edge
// transports (http or ssh) so local/single-writer spine.db isolation is never touched.
func (s *server) maybeSpawnRemoteSync(cfg *config.Config, immediate bool, nowMs int64) {
	if s.spawnSyncFn == nil || cfg == nil {
		return
	}
	envSyncURL := ""
	if s.getenv != nil {
		envSyncURL = s.getenv("H8S_SYNC_URL")
	}
	switch cfg.EffectiveSyncTransport(envSyncURL) {
	case config.SyncTransportHTTP, config.SyncTransportSSH:
	default:
		return
	}
	if syncer.ShouldSpawnBackgroundSync(s.paths, cfg, envSyncURL, immediate, nowMs) {
		_ = s.spawnSyncFn()
	}
}

func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<20))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil || d.Decode(new(any)) != io.EOF {
		http.Error(w, "invalid JSON request", http.StatusBadRequest)
		return false
	}
	return true
}

func (s *server) config() *config.Config {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cfg
}

func (s *server) state(w http.ResponseWriter, r *http.Request) {
	cfg := s.config()
	ids := r.URL.Query()["op_id"]
	st, err := s.reader.LoadOpeningStateWithReceipts(r.Context(), time.Now().UnixMilli(), "workspace:general", ids...)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	receipts := make(map[string]string)
	for _, id := range ids {
		if e, ok := st.ProcessedOps[id]; ok {
			receipts[id] = e.Status
		}
	}
	accounts := []config.WebAccount{cfg.WebRoute("*", "*")}
	for _, a := range cfg.WebAccounts {
		if a.Provider != "*" || a.AccountKey != "*" {
			accounts = append(accounts, cfg.WebRoute(a.Provider, a.AccountKey))
		}
	}
	pending := []spine.Proposal{}
	for _, p := range st.Proposals {
		if p.Status == "pending" {
			pending = append(pending, p)
		}
	}
	reply(w, map[string]any{
		"accounts": accounts, "domains": cfg.Domains, "default_domain": cfg.DefaultDomain,
		"snapshot_rev": st.Rev, "pending_outbox": st.PendingOutboxCount, "receipts": receipts,
		"proposals": pending, "core": map[string]spine.CoreFile{"self.md": st.CoreFiles["self.md"], "counterpart.md": st.CoreFiles["counterpart.md"]},
		"quotas": map[string]int{"self.md": cfg.Quotas.SelfMaxRunes, "counterpart.md": cfg.Quotas.CounterpartMaxRunes},
	})
}

func (s *server) open(w http.ResponseWriter, r *http.Request) {
	cfg := s.config()
	q := r.URL.Query()
	mode := q.Get("mode")
	if mode == "" {
		mode = "interactive"
	}
	if mode != "interactive" && mode != "worker" {
		http.Error(w, "invalid lens mode", 400)
		return
	}
	tier := q.Get("tier")
	if !opening.ValidTier(tier) {
		http.Error(w, "invalid opening tier", 400)
		return
	}
	a := config.WebAccount{Scope: q.Get("scope"), Domain: q.Get("domain")}
	provider, key := q.Get("provider"), q.Get("account_key")
	if provider != "" || key != "" {
		if err := config.ValidateWebIdentity(provider, key); err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		a = cfg.WebRoute(provider, key)
	}
	scope, domain, err := a.Lens(cfg)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	now := time.Now()
	nowMs := now.UnixMilli()
	st, err := s.reader.LoadOpeningState(r.Context(), nowMs, scope)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	// An explicit domain can narrow, never widen, the scope's visibility.
	lens := *cfg
	if a.Domain != "" {
		lens.ScopeVisibility = map[string][]string{scope: {domain}}
	}
	rendered := opening.Rendered{Scope: scope, Domain: domain, Mode: "off", SnapshotRev: st.Rev}
	if a.InjectMode != "off" {
		opts := opening.Options{
			Scope: scope, Domain: domain, Mode: mode, Tier: tier, NodeName: s.node.NodeName,
			OnlineStatus: syncer.OnlineStatus(s.paths, cfg, nowMs), Now: now,
		}
		opts.LoadStaticSync(s.paths.SnapshotDB(), st)
		rendered = opening.Render(&lens, st, opts)
		s.maybeSpawnRemoteSync(cfg, false, nowMs)
	}
	reply(w, struct {
		opening.Rendered
		Characters int               `json:"characters"`
		Account    config.WebAccount `json:"account"`
	}{rendered, utf8.RuneCountInString(rendered.XML), a})
}

func (s *server) update(a config.WebAccount) (*config.Config, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.Discovered {
		for _, old := range s.cfg.WebAccounts {
			if old.Provider == a.Provider && old.AccountKey == a.AccountKey && !old.CanFillLabel(a) {
				return s.cfg, nil
			}
		}
	}
	cfg, err := config.UpsertWebAccount(s.paths.ConfigFile(), a)
	if err != nil {
		return nil, err
	}
	s.cfg = cfg
	return cfg, nil
}

func (s *server) accounts(w http.ResponseWriter, r *http.Request) {
	var a config.WebAccount
	if !decode(w, r, &a) {
		return
	}
	cfg, err := s.update(a)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	reply(w, cfg.WebRoute(a.Provider, a.AccountKey))
}

func (s *server) syncChat(w http.ResponseWriter, r *http.Request) {
	var chat source.WebChat
	if !decode(w, r, &chat) {
		return
	}
	if err := chat.Validate(); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	cfg, err := s.update(config.WebAccount{Provider: chat.Provider, AccountKey: chat.AccountKey, Label: chat.AccountLabel, Discovered: true})
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	n, err := source.SyncWebChat(s.paths, cfg, chat)
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	reply(w, map[string]any{"changed": n, "account": cfg.WebRoute(chat.Provider, chat.AccountKey)})
}

func (s *server) verdict(w http.ResponseWriter, r *http.Request) {
	var v struct {
		TargetID          string `json:"target_id"`
		ExpectedCreatedAt int64  `json:"expected_created_at"`
		Verdict           string `json:"verdict"`
		Reason            string `json:"reason"`
	}
	if !decode(w, r, &v) {
		return
	}
	s.edits.Lock()
	defer s.edits.Unlock()
	now := time.Now().UnixMilli()
	st, err := s.reader.LoadOpeningState(r.Context(), now, "workspace:general")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	cfg := s.config()
	for _, p := range st.Proposals {
		if p.ID != v.TargetID || p.Status != "pending" || p.CreatedAt != v.ExpectedCreatedAt {
			continue
		}
		res, err := record.Execute(r.Context(), s.paths, cfg, s.reader, record.Request{
			Origin: outbox.OriginCLI, Action: outbox.KindProposal, NodeID: s.node.NodeID, NodeName: s.node.NodeName, NowMs: now,
			TargetID: p.ID, Domain: p.Domain, ExpectedCreatedAt: p.CreatedAt, Verdict: v.Verdict, Reason: v.Reason,
		})
		if err != nil {
			http.Error(w, err.Error(), 400)
			return
		}
		s.maybeSpawnRemoteSync(cfg, true, now)
		reply(w, res)
		return
	}
	http.Error(w, "proposal changed or already resolved", http.StatusConflict)
}

func (s *server) core(w http.ResponseWriter, r *http.Request) {
	var edit struct {
		Target   string `json:"target_file"`
		Content  string `json:"content"`
		Expected *int64 `json:"expected_updated_at"`
	}
	if !decode(w, r, &edit) {
		return
	}
	s.edits.Lock()
	defer s.edits.Unlock()
	now := time.Now().UnixMilli()
	st, err := s.reader.LoadOpeningState(r.Context(), now, "workspace:general")
	if err != nil {
		http.Error(w, err.Error(), 500)
		return
	}
	if edit.Target != "self.md" && edit.Target != "counterpart.md" {
		http.Error(w, "invalid core target", 400)
		return
	}
	current := st.CoreFiles[edit.Target]
	content := strings.TrimSpace(edit.Content)
	if content != "" && current.Content == content {
		reply(w, map[string]any{"unchanged": true, "updated_at": current.UpdatedAt})
		return
	}
	if edit.Expected != nil && current.UpdatedAt != *edit.Expected {
		http.Error(w, fmt.Sprintf("%s has changed, reload before saving", edit.Target), http.StatusConflict)
		return
	}
	cfg := s.config()
	id, err := record.QueueCoreEdit(s.paths, cfg, s.node, edit.Target, content, now)
	if err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	s.maybeSpawnRemoteSync(cfg, true, now)
	reply(w, map[string]any{"op_id": id, "status": "queued", "updated_at": now})
}
