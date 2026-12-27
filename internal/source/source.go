package source

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/config"
)

var (
	// ErrSessionUnavailable indicates a session cannot currently be read (e.g. HTTP 404 or 503 uncached gone/offline).
	// Callers MUST skip without sealing watermarks and MUST NEVER interpret this as an explicit forget/redaction.
	ErrSessionUnavailable = errors.New("source session unavailable")

	// ErrSessionIncomplete indicates the source copy is stale, incomplete, or changed revision mid-pagination.
	// Callers MUST skip without sealing watermarks and retry on a subsequent cycle.
	ErrSessionIncomplete = errors.New("source session incomplete or stale")
)

// Reader abstracts read-only transcript ingestion across h8c control.sock and local JSONL directories (doc 02 §I.1).
type Reader interface {
	SourceID() string
	// ScanCandidates returns sessions updated at or after sinceUnixMs.
	ScanCandidates(ctx context.Context, sinceUnixMs int64) ([]SessionCandidate, error)
	// LoadMessages reads messages of a specific session identified by ref.
	// Normal incremental reads pass afterMsgID = prev.last_msg_id and fromSeq = 0.
	// Full reads / prefix verification / MCP back-binding pass afterMsgID = 0, fromSeq = 0.
	// When fromSeq > 0, returned messages are filtered to msg.Seq >= fromSeq.
	LoadMessages(ctx context.Context, ref SessionRef, afterMsgID int64, fromSeq int64) (MessageBatch, error)
	// ScanForgotten returns ONLY explicitly forgotten sessions (purged=1 or pending_forget=1).
	// Routine 30-day expiry (deleted=1 / gone=1) MUST NEVER appear here.
	ScanForgotten(ctx context.Context) ([]ForgottenRef, error)
}

// RecordLocator narrows the cold-path candidate set using the archive's
// tool-output search. Hits are addresses, never evidence of a write.
type RecordLocator interface {
	FindRecordCandidates(ctx context.Context, nodeID, opID string) ([]RecordCandidate, error)
}

// RecordCandidate also carries the message addresses that must still be
// present on re-read. Other source adapters may enumerate whole sessions.
type RecordCandidate struct {
	SessionCandidate
	Hits         []RecordHit
	ScannedSince int64 // earliest time covered by the tool-output search, in Unix ms
}

type RecordHit struct{ ID, Rev int64 }

// SessionRef uniquely addresses a session inside a source.
type SessionRef struct {
	SourceID   string
	NodeID     string
	NodeName   string
	SessionKey string
	Locator    string // Optional adapter-specific locator (e.g. relative path for jsonl)
}

// WebLens holds compile-time routing metadata resolved from web_accounts for webchat:* sessions.
type WebLens struct {
	Scope, Domain  string
	Revision       int64
	ArchiveOnly    bool
	ExplicitScope  bool
	ExplicitDomain bool
}

// SessionCandidate describes one candidate session returned by ScanCandidates.
type SessionCandidate struct {
	Ref          SessionRef
	Agent        string
	Title        string
	Project      string
	ProjectPath  string
	Branch       string
	Model        string
	App          string
	Parent       string
	Spawned      bool
	Gone         bool
	Online       bool
	CreatedAtMs  int64
	UpdatedAtMs  int64
	MessageCount int64
	Files        []string
	Web          *WebLens // Present only on routed webchat transcripts.
}

// MessageBatch is the result of LoadMessages for a single session.
type MessageBatch struct {
	Messages          []RawMessage
	Rev               int64
	Stale             bool
	Incomplete        bool
	Unavailable       bool
	UnavailableStatus int
	UnavailableReason string
	Session           *SessionCandidate
}

// RawMessage is a single transcript message preserved faithfully from the source.
type RawMessage struct {
	ID           int64      `json:"id"`
	Seq          int64      `json:"seq"`
	Role         string     `json:"role"`
	Time         int64      `json:"time,omitempty"` // Unix ms
	Text         string     `json:"text"`
	Kind         string     `json:"kind,omitempty"`
	Sidechain    string     `json:"sidechain,omitempty"`
	Thinking     string     `json:"thinking,omitempty"`
	Calls        []ToolCall `json:"calls,omitempty"`
	Truncated    bool       `json:"truncated,omitempty"`
	CallsDropped int        `json:"calls_dropped,omitempty"`
	Model        string     `json:"model,omitempty"`
	Anchor       string     `json:"anchor,omitempty"`
	ScopeHint    string     `json:"scope_hint,omitempty"`
}

// ToolCall represents a single tool invocation nested inside an assistant message.
type ToolCall struct {
	Call      string     `json:"call,omitempty"`
	Tool      string     `json:"tool"`
	Input     string     `json:"input,omitempty"`
	Output    string     `json:"output,omitempty"`
	Error     bool       `json:"error,omitempty"`
	Agent     string     `json:"agent,omitempty"`
	Truncated bool       `json:"truncated,omitempty"`
	Files     []ToolFile `json:"files,omitempty"`
}

// ToolFile records an explicit file argument on a tool call.
type ToolFile struct {
	Path string `json:"path"`
	Op   string `json:"op"` // "change" | "delete" | "read"
}

// ForgottenRef identifies an explicitly forgotten session returned by ScanForgotten.
type ForgottenRef struct {
	NodeID        string `json:"node_id"`
	NodeName      string `json:"node"`
	SessionKey    string `json:"key"`
	Purged        bool   `json:"purged"`
	PendingForget bool   `json:"pending_forget"`
}

// NewReader constructs a source.Reader from SourceConfig.
func NewReader(cfg config.SourceConfig) (Reader, error) {
	driver := strings.ToLower(strings.TrimSpace(cfg.Driver))
	if driver == "" {
		if strings.TrimSpace(cfg.JSONLDir) != "" && strings.TrimSpace(cfg.ControlSock) == "" {
			driver = "jsonl"
		} else {
			driver = "h8c"
		}
	}
	switch driver {
	case "h8c":
		return NewH8CReader(cfg.ControlSock), nil
	case "jsonl":
		if strings.TrimSpace(cfg.JSONLDir) == "" {
			return nil, fmt.Errorf("source.driver=jsonl requires source.jsonl_dir")
		}
		return NewJSONLReader(config.ExpandHome(cfg.JSONLDir)), nil
	default:
		return nil, fmt.Errorf("unsupported source.driver %q (expected h8c|jsonl)", cfg.Driver)
	}
}

// FormatH8CAnchor builds a canonical h8c://<node>/<session_key>#id<msg_id> provenance anchor.
// Prefers readable nodeName when safe for URI path segment; falls back to immutable nodeID.
func FormatH8CAnchor(nodeName, nodeID, sessionKey string, msgID int64) string {
	node := strings.TrimSpace(nodeName)
	if node == "" || strings.ContainsAny(node, " \t\r\n/@#[]?,") {
		node = strings.TrimSpace(nodeID)
	}
	if node == "" {
		node = "local"
	}
	return fmt.Sprintf("h8c://%s/%s#id%d", node, sessionKey, msgID)
}
