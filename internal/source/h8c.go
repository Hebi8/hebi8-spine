package source

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
)

const (
	h8cSessionsPageLimit = 200
	h8cMessagesPageLimit = 500
	h8cPurgedPageLimit   = 500
	h8cMaxPages          = 2000
	h8cMaxRevRetries     = 2
	h8cMaxResponseBytes  = 16 << 20
)

// H8CReader reads sessions, messages, and explicit forget tombstones exclusively over
// h8c's Unix Domain Socket control.sock (ZERO direct sessions.db access).
type H8CReader struct {
	sockPath string
	client   *http.Client
	cfg      *config.Config
}

// NewH8CReader constructs a pure-Go Unix Domain Socket adapter for h8c control.sock.
// If sockPath is empty, resolves control.sock under config.ResolveH8CDir().
func NewH8CReader(sockPath string) *H8CReader {
	p := strings.TrimSpace(sockPath)
	if p != "" {
		p = config.ExpandHome(p)
	} else {
		p = filepath.Join(config.ResolveH8CDir(), "control.sock")
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", p)
		},
		MaxIdleConns:    4,
		IdleConnTimeout: 30 * time.Second,
	}
	return &H8CReader{
		sockPath: p,
		client: &http.Client{
			Transport:     tr,
			Timeout:       30 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}
}

// WithWebRoutes attaches optional web_accounts routing configuration so webchat:*
// sessions read from h8c resolve Scope, Domain, ExplicitScope, and ArchiveOnly.
func (r *H8CReader) WithWebRoutes(cfg *config.Config) *H8CReader {
	if r == nil {
		return nil
	}
	cp := *r
	cp.cfg = cfg
	return &cp
}

// SockPath returns the resolved Unix Domain Socket path.
func (r *H8CReader) SockPath() string { return r.sockPath }

// SourceID returns "h8c".
func (r *H8CReader) SourceID() string { return "h8c" }

type h8cEntry struct {
	Ref         string   `json:"ref"`
	NodeID      string   `json:"node_id"`
	Node        string   `json:"node"`
	Online      bool     `json:"online"`
	Gone        bool     `json:"gone"`
	Key         string   `json:"key"`
	Agent       string   `json:"agent"`
	Title       string   `json:"title"`
	Project     string   `json:"project"`
	ProjectPath string   `json:"project_path"`
	Branch      string   `json:"branch"`
	Model       string   `json:"model"`
	CreatedAt   string   `json:"created_at"`
	UpdatedAt   string   `json:"updated_at"`
	Messages    int64    `json:"messages"`
	Parent      string   `json:"parent"`
	Spawned     bool     `json:"spawned"`
	App         string   `json:"app"`
	Files       []string `json:"files"`
}

type h8cListing struct {
	Sessions []h8cEntry `json:"sessions"`
	Next     string     `json:"next"`
}

type h8cMessage struct {
	ID           int64      `json:"id"`
	Seq          int64      `json:"seq"`
	Sidechain    string     `json:"sidechain"`
	Role         string     `json:"role"`
	Time         int64      `json:"time"`
	Text         string     `json:"text"`
	Truncated    bool       `json:"truncated"`
	Kind         string     `json:"kind"`
	Thinking     string     `json:"thinking"`
	Calls        []ToolCall `json:"calls"`
	CallsDropped int        `json:"calls_dropped"`
	Model        string     `json:"model"`
}

type h8cReading struct {
	Rev        int64        `json:"rev"`
	CopyRev    int64        `json:"copy_rev"`
	Session    h8cEntry     `json:"session"`
	Messages   []h8cMessage `json:"messages"`
	Next       int64        `json:"next"`
	From       string       `json:"from"`
	Stale      bool         `json:"stale"`
	Incomplete bool         `json:"incomplete"`
	Note       string       `json:"note"`
}

type h8cPurgedPage struct {
	Sessions []ForgottenRef `json:"sessions"`
	Next     string         `json:"next"`
}

// ScanCandidates paginates GET /v1/sessions?since=<unix_ms>&limit=200&after=<cursor> until next=="".
func (r *H8CReader) ScanCandidates(ctx context.Context, sinceUnixMs int64) ([]SessionCandidate, error) {
	var out []SessionCandidate
	after := ""
	seenCursors := make(map[string]bool)

	for page := 0; page < h8cMaxPages; page++ {
		q := url.Values{}
		q.Set("limit", strconv.Itoa(h8cSessionsPageLimit))
		if sinceUnixMs > 0 {
			q.Set("since", strconv.FormatInt(sinceUnixMs, 10))
		}
		if after != "" {
			q.Set("after", after)
		}

		body, status, err := r.get(ctx, "/v1/sessions?"+q.Encode())
		if err != nil {
			return nil, fmt.Errorf("h8c scan candidates: %w", err)
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("h8c /v1/sessions returned HTTP %d: %s", status, strings.TrimSpace(string(body)))
		}

		var listing h8cListing
		if err := json.Unmarshal(body, &listing); err != nil {
			return nil, fmt.Errorf("decode h8c /v1/sessions: %w", err)
		}
		for _, e := range listing.Sessions {
			out = append(out, entryToCandidateWithConfig(e, r.cfg))
		}
		if listing.Next == "" {
			break
		}
		if page+1 == h8cMaxPages {
			return nil, ErrSessionIncomplete
		}
		if seenCursors[listing.Next] {
			return nil, fmt.Errorf("h8c /v1/sessions pagination cursor repeated: %q", listing.Next)
		}
		seenCursors[listing.Next] = true
		after = listing.Next
	}
	return out, nil
}

// LoadMessages paginates GET /v1/sessions/messages?node=<node>&key=<key>&after=<msg_id>&limit=500
// following top-level next until next == 0 (including byte-budgeted short pages).
// Retries up to 2 times from scratch if top-level rev changes across pages.
// Returns ErrSessionUnavailable on HTTP 404/503 and ErrSessionIncomplete on stale/incomplete.
func (r *H8CReader) LoadMessages(ctx context.Context, ref SessionRef, afterMsgID int64, fromSeq int64) (MessageBatch, error) {
	if strings.TrimSpace(ref.SessionKey) == "" {
		return MessageBatch{}, fmt.Errorf("h8c load messages: empty session_key")
	}
	nodeParam := strings.TrimSpace(ref.NodeID)
	if nodeParam == "" {
		nodeParam = strings.TrimSpace(ref.NodeName)
	}

	if afterMsgID < 0 {
		afterMsgID = 0
	}

	for attempt := 0; attempt <= h8cMaxRevRetries; attempt++ {
		cursor := afterMsgID
		var firstRev int64
		var allMsgs []RawMessage
		var sessCand *SessionCandidate
		revChanged := false

		for page := 0; page < h8cMaxPages; page++ {
			q := url.Values{}
			if nodeParam != "" {
				q.Set("node", nodeParam)
			}
			q.Set("key", ref.SessionKey)
			q.Set("after", strconv.FormatInt(cursor, 10))
			q.Set("limit", strconv.Itoa(h8cMessagesPageLimit))

			body, status, err := r.get(ctx, "/v1/sessions/messages?"+q.Encode())
			if err != nil {
				return MessageBatch{}, fmt.Errorf("h8c load messages %s/%s: %w", nodeParam, ref.SessionKey, err)
			}
			if status == http.StatusNotFound || status == http.StatusServiceUnavailable {
				reason := strings.TrimSpace(string(body))
				batch := MessageBatch{
					Unavailable:       true,
					UnavailableStatus: status,
					UnavailableReason: reason,
				}
				return batch, fmt.Errorf("%w: HTTP %d for %s/%s: %s", ErrSessionUnavailable, status, nodeParam, ref.SessionKey, reason)
			}
			if status != http.StatusOK {
				return MessageBatch{}, fmt.Errorf("h8c /v1/sessions/messages returned HTTP %d: %s", status, strings.TrimSpace(string(body)))
			}

			var rd h8cReading
			if err := json.Unmarshal(body, &rd); err != nil {
				return MessageBatch{}, fmt.Errorf("decode h8c /v1/sessions/messages: %w", err)
			}

			if (rd.Session.NodeID != "" && ref.NodeID != "" && rd.Session.NodeID != ref.NodeID) || (rd.Session.Key != "" && rd.Session.Key != ref.SessionKey) {
				return MessageBatch{Incomplete: true}, ErrSessionIncomplete
			}
			if page == 0 {
				firstRev = rd.Rev
				if rd.Session.Key != "" || rd.Session.NodeID != "" || rd.Session.Node != "" {
					c := entryToCandidateWithConfig(rd.Session, r.cfg)
					sessCand = &c
				}
			} else if rd.Rev != firstRev {
				revChanged = true
				break
			}

			if rd.Stale || rd.Incomplete {
				batch := MessageBatch{
					Messages:   allMsgs,
					Rev:        rd.Rev,
					Stale:      rd.Stale,
					Incomplete: rd.Incomplete,
					Session:    sessCand,
				}
				return batch, fmt.Errorf("%w: %s/%s stale=%v incomplete=%v", ErrSessionIncomplete, nodeParam, ref.SessionKey, rd.Stale, rd.Incomplete)
			}

			nodeName := ref.NodeName
			nodeID := ref.NodeID
			if sessCand != nil {
				if nodeName == "" {
					nodeName = sessCand.Ref.NodeName
				}
				if nodeID == "" {
					nodeID = sessCand.Ref.NodeID
				}
			}

			for _, m := range rd.Messages {
				allMsgs = append(allMsgs, RawMessage{
					ID:           m.ID,
					Seq:          m.Seq,
					Role:         m.Role,
					Time:         m.Time,
					Text:         m.Text,
					Kind:         m.Kind,
					Sidechain:    m.Sidechain,
					Thinking:     m.Thinking,
					Calls:        m.Calls,
					Truncated:    m.Truncated,
					CallsDropped: m.CallsDropped,
					Model:        m.Model,
					Anchor:       FormatH8CAnchor(nodeName, nodeID, ref.SessionKey, m.ID),
				})
			}

			// CRITICAL: follow next until next == 0 even when len(rd.Messages) < limit (byte budget cutoff).
			if rd.Next == 0 {
				break
			}
			if page+1 == h8cMaxPages {
				return MessageBatch{Incomplete: true}, ErrSessionIncomplete
			}
			if rd.Next <= cursor {
				return MessageBatch{
					Messages:   allMsgs,
					Rev:        firstRev,
					Incomplete: true,
					Session:    sessCand,
				}, fmt.Errorf("%w: non-advancing next cursor %d <= %d for %s/%s", ErrSessionIncomplete, rd.Next, cursor, nodeParam, ref.SessionKey)
			}
			cursor = rd.Next
		}

		if !revChanged {
			if fromSeq > 0 {
				filtered := make([]RawMessage, 0, len(allMsgs))
				for _, m := range allMsgs {
					if m.Seq >= fromSeq {
						filtered = append(filtered, m)
					}
				}
				allMsgs = filtered
			}
			return MessageBatch{
				Messages: allMsgs,
				Rev:      firstRev,
				Session:  sessCand,
			}, nil
		}
	}

	return MessageBatch{Incomplete: true}, fmt.Errorf("%w: rev changed across pages after %d retries for %s/%s", ErrSessionIncomplete, h8cMaxRevRetries, nodeParam, ref.SessionKey)
}

// ScanForgotten paginates GET /v1/sessions/purged?limit=500&after=<cursor> until next == "".
// Returns ONLY entries where purged == true || pending_forget == true.
func (r *H8CReader) ScanForgotten(ctx context.Context) ([]ForgottenRef, error) {
	var out []ForgottenRef
	after := ""
	seenCursors := make(map[string]bool)

	for page := 0; page < h8cMaxPages; page++ {
		q := url.Values{}
		q.Set("limit", strconv.Itoa(h8cPurgedPageLimit))
		if after != "" {
			q.Set("after", after)
		}

		body, status, err := r.get(ctx, "/v1/sessions/purged?"+q.Encode())
		if err != nil {
			return nil, fmt.Errorf("h8c scan forgotten: %w", err)
		}
		if status != http.StatusOK {
			return nil, fmt.Errorf("h8c /v1/sessions/purged returned HTTP %d: %s", status, strings.TrimSpace(string(body)))
		}

		var pg h8cPurgedPage
		if err := json.Unmarshal(body, &pg); err != nil {
			return nil, fmt.Errorf("decode h8c /v1/sessions/purged: %w", err)
		}
		for _, item := range pg.Sessions {
			if !item.Purged && !item.PendingForget {
				continue
			}
			if item.NodeID == "" || item.SessionKey == "" {
				continue
			}
			out = append(out, item)
		}
		if pg.Next == "" {
			break
		}
		if page+1 == h8cMaxPages {
			return nil, ErrSessionIncomplete
		}
		if seenCursors[pg.Next] {
			return nil, fmt.Errorf("h8c /v1/sessions/purged pagination cursor repeated: %q", pg.Next)
		}
		seenCursors[pg.Next] = true
		after = pg.Next
	}
	return out, nil
}

func (r *H8CReader) get(ctx context.Context, pathAndQuery string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://h8c"+pathAndQuery, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, h8cMaxResponseBytes+1))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	if len(body) > h8cMaxResponseBytes {
		return nil, resp.StatusCode, ErrSessionIncomplete
	}
	return body, resp.StatusCode, nil
}

func entryToCandidate(e h8cEntry) SessionCandidate {
	return entryToCandidateWithConfig(e, nil)
}

func entryToCandidateWithConfig(e h8cEntry, cfg *config.Config) SessionCandidate {
	createdMs := parseRFC3339Ms(e.CreatedAt)
	updatedMs := parseRFC3339Ms(e.UpdatedAt)
	nodeName := strings.TrimSpace(e.Node)
	if nodeName == "" {
		nodeName = strings.TrimSpace(e.NodeID)
	}
	return SessionCandidate{
		Ref: SessionRef{
			SourceID:   "h8c",
			NodeID:     strings.TrimSpace(e.NodeID),
			NodeName:   nodeName,
			SessionKey: strings.TrimSpace(e.Key),
		},
		Agent:        e.Agent,
		Title:        e.Title,
		Project:      e.Project,
		ProjectPath:  e.ProjectPath,
		Branch:       e.Branch,
		Model:        e.Model,
		App:          e.App,
		Parent:       e.Parent,
		Spawned:      e.Spawned,
		Gone:         e.Gone,
		Online:       e.Online,
		CreatedAtMs:  createdMs,
		UpdatedAtMs:  updatedMs,
		MessageCount: e.Messages,
		Files:        e.Files,
		Web:          resolveH8CWebLens(cfg, e),
	}
}

func resolveH8CWebLens(cfg *config.Config, e h8cEntry) *WebLens {
	key := strings.TrimSpace(e.Key)
	if !strings.HasPrefix(key, "webchat:") {
		return nil
	}
	provider := strings.ToLower(strings.TrimSpace(e.App))
	if provider == "" {
		rawProv, _, _ := strings.Cut(strings.TrimPrefix(key, "webchat:"), ":")
		provider = strings.ToLower(strings.TrimSpace(rawProv))
	}
	proj := strings.TrimSpace(e.Project)
	accountKey := strings.TrimSpace(e.ProjectPath)
	if strings.HasPrefix(accountKey, "/") {
		accountKey = ""
	} else if accountKey == proj && accountKey != "" {
		explicit := false
		if cfg != nil {
			for _, a := range cfg.WebAccounts {
				if a.Provider == provider && a.AccountKey == accountKey {
					explicit = true
					break
				}
			}
		}
		if !explicit {
			accountKey = ""
		}
	}
	var route config.WebAccount
	if cfg != nil {
		if accountKey != "" {
			route = cfg.WebRoute(provider, accountKey)
		} else {
			var unique string
			count := 0
			for _, a := range cfg.WebAccounts {
				if a.Provider == provider && a.AccountKey != "" && a.AccountKey != "*" {
					unique = a.AccountKey
					count++
				}
			}
			if count == 1 {
				route = cfg.WebRoute(provider, unique)
			} else {
				route = cfg.WebRoute(provider, "")
			}
		}
	}
	policy := strings.ToLower(strings.TrimSpace(route.CompilePolicy))
	archiveOnly := policy == "archive_only" || policy == "skip" || policy == "ignore"
	legacyWork := false
	if proj == "repo:webchat-work" {
		proj = ""
		legacyWork = true
	}
	scope, explicitScope := "workspace:general", false
	if proj != "" && proj != "workspace:general" {
		scope, explicitScope = proj, true
	} else if rs := strings.TrimSpace(route.Scope); rs != "" && rs != "workspace:general" {
		scope, explicitScope = rs, true
	}
	domain, explicitDomain := "", false
	if rd := strings.TrimSpace(route.Domain); rd != "" && (cfg == nil || cfg.HasDomain(rd)) {
		domain, explicitDomain = rd, true
	} else if legacyWork && (cfg == nil || cfg.HasDomain("work")) {
		domain, explicitDomain = "work", true
	} else if cfg != nil {
		domain, _ = cfg.ResolveDomain(scope, "")
	}
	return &WebLens{
		Scope:          scope,
		Domain:         domain,
		ArchiveOnly:    archiveOnly,
		ExplicitScope:  explicitScope,
		ExplicitDomain: explicitDomain,
	}
}

func parseRFC3339Ms(raw string) int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0
	}
	if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		return t.UnixMilli()
	}
	if t, err := time.Parse(time.RFC3339, raw); err == nil {
		return t.UnixMilli()
	}
	if n, err := strconv.ParseInt(raw, 10, 64); err == nil {
		return n
	}
	return 0
}

// FindRecordCandidates uses a single bounded, node-specific literal search.
// A partial or capped result cannot establish uniqueness. Only LoadMessages
// can verify a receipt, so discard snippets and repeated hits here.
func (r *H8CReader) FindRecordCandidates(ctx context.Context, nodeID, opID string) ([]RecordCandidate, error) {
	q := url.Values{"q": {opID}, "node": {nodeID}, "limit": {"100"}}
	body, status, err := r.get(ctx, "/v1/sessions/search?"+q.Encode())
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, ErrSessionUnavailable
	}
	var page struct {
		More, Partial, Incomplete, Truncated bool
		ScannedSince                         int64 `json:"scanned_since"`
		Nodes                                []struct {
			Partial, Incomplete, Truncated, Failed bool
			Error                                  string
			Searched                               string
			ID, Name                               string
			ScannedSince                           int64  `json:"scanned_since"`
			NodeID                                 string `json:"node_id"`
		}
		Hits []struct {
			RecordHit
			Ref, Node, Key string
			NodeID         string `json:"node_id"`
		}
	}
	if err := json.Unmarshal(body, &page); err != nil {
		return nil, err
	}
	if len(page.Nodes) == 0 || page.More || page.Partial || page.Incomplete || page.Truncated || len(page.Hits) >= 100 {
		return nil, ErrSessionIncomplete
	}
	// A node-filtered query still reports how much of that node h8c
	// searched. An offline collection of copies is not complete coverage.
	scannedSince := page.ScannedSince
	var nodeName string
	for _, n := range page.Nodes {
		if n.ID == "" {
			n.ID = n.NodeID
		}
		if n.ID != nodeID || n.NodeID != "" && n.NodeID != nodeID ||
			n.Partial || n.Incomplete || n.Truncated || n.Failed || n.Error != "" ||
			(n.Searched != "live" && n.Searched != "archive") {
			return nil, ErrSessionIncomplete
		}
		nodeName = n.Name
		scannedSince = max(scannedSince, n.ScannedSince)
	}
	seen := make(map[string]int)
	var candidates []RecordCandidate
	for _, hit := range page.Hits {
		name, key, ok := strings.Cut(hit.Ref, "/")
		if !ok {
			name, key = hit.Node, hit.Key
		}
		if hit.ID <= 0 || name == "" || key == "" || hit.Key != "" && hit.Key != key ||
			hit.NodeID != "" && hit.NodeID != nodeID || nodeName != "" && name != nodeName && name != nodeID {
			return nil, ErrSessionIncomplete
		}
		index, found := seen[key]
		if !found {
			index = len(candidates)
			seen[key] = index
			ref := SessionRef{SourceID: r.SourceID(), NodeID: nodeID, NodeName: name, SessionKey: key}
			candidates = append(candidates, RecordCandidate{SessionCandidate: SessionCandidate{Ref: ref}, ScannedSince: scannedSince})
		}
		candidates[index].Hits = append(candidates[index].Hits, hit.RecordHit)
	}
	return candidates, nil
}
