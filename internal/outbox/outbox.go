package outbox

import (
	"bufio"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/lock"
)

const EnvelopeVersion = 1

const (
	KindSessionBind = "session_bind"
	KindRule        = "rule"
	KindNote        = "note"
	KindHandoff     = "handoff"
	KindRetract     = "retract"
	KindProposal    = "proposal"
	KindCoreEdit    = "core_edit"

	OriginCLI  = "cli"
	OriginMCP  = "mcp"
	OriginHook = "hook"
)

// Op is the unified outbox.jsonl operation envelope (doc 03 §IV.2.A).
type Op struct {
	V          int             `json:"v"`
	OpID       string          `json:"op_id"`
	Kind       string          `json:"kind"`
	Origin     string          `json:"origin"`
	NodeID     string          `json:"node_id"`
	SessionKey string          `json:"session_key"`
	CreatedAt  int64           `json:"created_at"`
	HumanQuote string          `json:"human_quote,omitempty"`
	Caller     *Caller         `json:"caller,omitempty"`
	Payload    json.RawMessage `json:"payload"`
}

// Caller captures the launch context at enqueue time. Only the stdio
// adapter supplies it. Older queues have no proof of caller identity.
type Caller struct {
	Generation     int      `json:"generation,omitempty"` // number of preceding off transitions
	BindNonce      string   `json:"bind_nonce,omitempty"`
	HookBound      bool     `json:"hook_bound,omitempty"`
	CallIDHash     string   `json:"call_id_hash,omitempty"`
	Scope          string   `json:"scope,omitempty"`
	Domain         string   `json:"domain,omitempty"`
	PersonaMode    string   `json:"persona_mode,omitempty"`
	VisibleDomains []string `json:"visible_domains,omitempty"`
}

// CallIDHash supports hosts that forward an opaque per-call ID as the
// JSON-RPC request ID and archive the same ID even when output is absent.
// Sequential counters are not cross-session correlation identifiers.
func CallIDHash(id string) string {
	if len(id) < 16 {
		return ""
	}
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

func (op Op) BoundCaller() bool {
	return op.Caller != nil && op.SessionKey != "" && op.SessionKey != "mcp:default" && op.Caller.Scope != "" && op.Caller.Domain != ""
}

// SessionBindPayload records session binding metadata emitted by h8s hook.
type SessionBindPayload struct {
	Generation    int    `json:"generation,omitempty"` // number of preceding off transitions
	BindNonce     string `json:"bind_nonce,omitempty"`
	NodeID        string `json:"node_id"`
	NodeName      string `json:"node_name"`
	SessionKey    string `json:"session_key"`
	Host          string `json:"host"`
	HostSessionID string `json:"host_session_id,omitempty"`
	Scope         string `json:"scope"`
	Domain        string `json:"domain"`
	ParentRef     string `json:"parent_ref,omitempty"`
	PersonaMode   string `json:"persona_mode"`
	BoundAt       int64  `json:"bound_at"`
}

// RulePayload creates or updates a slot_rule.
type RulePayload struct {
	DomainInferred  bool   `json:"domain_inferred,omitempty"`
	SlotKey         string `json:"slot_key"`
	Domain          string `json:"domain"`
	Category        string `json:"category"`
	ScopeFilter     string `json:"scope_filter"`
	Statement       string `json:"statement"`
	Premise         string `json:"premise,omitempty"`
	AuthorityAnchor string `json:"authority_anchor"`
	DecidedAt       int64  `json:"decided_at"`
}

// NotePayload creates an event_note.
// ScopeInferred and DomainInferred mark values derived from ambient defaults rather than
// explicit caller overrides; legacy ops that omit both flags default to false (preserving attribution).
type NotePayload struct {
	ID              string   `json:"id,omitempty"`
	OccurredAt      int64    `json:"occurred_at"`
	DayLocal        string   `json:"day_local,omitempty"`
	Scope           string   `json:"scope"`
	Domain          string   `json:"domain"`
	ScopeInferred   bool     `json:"scope_inferred,omitempty"`
	DomainInferred  bool     `json:"domain_inferred,omitempty"`
	Kind            string   `json:"kind"`
	StatusTag       string   `json:"status_tag"`
	ActorKind       string   `json:"actor_kind"`
	NodeID          string   `json:"node_id,omitempty"`
	AuthorModel     string   `json:"author_model,omitempty"`
	Title           string   `json:"title"`
	Decision        string   `json:"decision"`
	TechWhy         string   `json:"tech_why,omitempty"`
	HumanQuote      string   `json:"human_quote,omitempty"`
	Premise         string   `json:"premise,omitempty"`
	PainSummary     string   `json:"pain_summary,omitempty"`
	Anchors         []string `json:"anchors"`
	AuthorityAnchor string   `json:"authority_anchor,omitempty"`
	SupersedesID    string   `json:"supersedes_id,omitempty"`
}

// HandoffPayload creates or updates an open_works handoff entry.
type HandoffPayload struct {
	ScopeInferred  bool   `json:"scope_inferred,omitempty"`
	DomainInferred bool   `json:"domain_inferred,omitempty"`
	WorkKey        string `json:"work_key"`
	Scope          string `json:"scope"`
	Domain         string `json:"domain"`
	NodeID         string `json:"node_id"`
	Actor          string `json:"actor"`
	Summary        string `json:"summary"`
	NextStep       string `json:"next_step,omitempty"`
	Anchor         string `json:"anchor"`
	UpdatedAt      int64  `json:"updated_at"`
	Status         string `json:"status"`
}

// RetractPayload retracts a note (n_...) or retires a rule slot (slot:<slot_key>).
type RetractPayload struct {
	TargetID        string `json:"target_id"`
	Reason          string `json:"reason,omitempty"`
	AuthorityAnchor string `json:"authority_anchor"`
	DecidedAt       int64  `json:"decided_at"`
}

// ProposalPayload approves or rejects a pending self-iteration proposal.
type ProposalPayload struct {
	TargetID          string `json:"target_id"`
	Verdict           string `json:"verdict"` // "approve" | "reject"
	ExpectedCreatedAt int64  `json:"expected_created_at"`
	Reason            string `json:"reason,omitempty"`
	ResolutionAnchor  string `json:"resolution_anchor"`
	ResolvedAt        int64  `json:"resolved_at"`
}

// CoreEditPayload edits self.md or counterpart.md.
type CoreEditPayload struct {
	TargetFile      string   `json:"target_file"` // "self.md" | "counterpart.md"
	Content         string   `json:"content"`
	EvidenceAnchors []string `json:"evidence_anchors"`
	AuthorModel     string   `json:"author_model"`
	UpdatedAt       int64    `json:"updated_at"`
}

// ProcessedEntry represents a terminal reconciliation row in processed_ops.
type ProcessedEntry struct {
	OpID        string
	Kind        string
	Status      string // "applied" | "rejected"
	Reason      string
	ProcessedAt int64
}

// DeterministicBindOpID computes "bind_" + hex(sha256(nodeID + "\x00" + sessionKey + "\x00" + personaMode))[:24].
func DeterministicBindOpID(nodeID, sessionKey, personaMode string) string {
	h := sha256.New()
	h.Write([]byte(nodeID))
	h.Write([]byte{0})
	h.Write([]byte(sessionKey))
	h.Write([]byte{0})
	h.Write([]byte(personaMode))
	return "bind_" + hex.EncodeToString(h.Sum(nil))[:24]
}

// BindingID keeps the original IDs for generation zero. An off receipt
// revokes exactly the writes made since the preceding off, even after prune.
func BindingID(nodeID, sessionKey, mode string, generation int) string {
	if generation > 0 {
		mode += fmt.Sprintf(":%d", generation)
	}
	return DeterministicBindOpID(nodeID, sessionKey, mode)
}

// NewBindNonce generates a random 12-hex-char binding epoch nonce.
func NewBindNonce() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	return hex.EncodeToString(b[:])
}

// BindingIDWithNonce scopes deterministic binding IDs by bindNonce when present
// so reopens after stale-snapshot eviction never collide with prior off receipts.
// Empty bindNonce preserves exact legacy BindingID behavior.
func BindingIDWithNonce(nodeID, sessionKey, mode string, generation int, bindNonce string) string {
	if n := strings.TrimSpace(bindNonce); n != "" {
		return DeterministicBindOpID(nodeID, sessionKey, mode+"#"+n)
	}
	return BindingID(nodeID, sessionKey, mode, generation)
}

func (op Op) ClosingID() string {
	if op.Caller == nil {
		return BindingID(op.NodeID, op.SessionKey, "off", 0)
	}
	return BindingIDWithNonce(op.NodeID, op.SessionKey, "off", op.Caller.Generation, op.Caller.BindNonce)
}

// NewOpID generates a random 24-hex-char operation ID with prefix (default "op").
func NewOpID(prefix string) string {
	if prefix == "" {
		prefix = "op"
	}
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("crypto/rand failed: %v", err))
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

// MarshalPayload marshals any typed payload into json.RawMessage.
func MarshalPayload(v any) (json.RawMessage, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return json.RawMessage(b), nil
}

// ReadAll reads all operations from outbox.jsonl without taking any lock.
// Returns (nil, nil) if the file does not exist yet.
func ReadAll(outboxPath string) ([]Op, error) {
	ops, _, err := readAllWithCorrupt(outboxPath)
	return ops, err
}

func readAllWithCorrupt(outboxPath string) ([]Op, [][]byte, error) {
	f, err := os.Open(outboxPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("open outbox %s: %w", outboxPath, err)
	}
	defer f.Close()

	reader := bufio.NewReaderSize(f, 64*1024)
	var ops []Op
	var corrupt [][]byte
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			trimmed := strings.TrimSpace(string(line))
			if trimmed != "" {
				var op Op
				if uerr := json.Unmarshal([]byte(trimmed), &op); uerr == nil && op.OpID != "" {
					ops = append(ops, op)
				} else {
					corrupt = append(corrupt, []byte(trimmed))
				}
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return nil, nil, fmt.Errorf("read outbox %s: %w", outboxPath, err)
		}
	}
	return ops, corrupt, nil
}

// Append acquires exclusive flock on lockPath BEFORE opening outboxPath (O_APPEND|O_CREATE|O_WRONLY, 0600),
// preventing writes to orphaned inodes replaced by Prune.
// Fsync is invoked ONLY when doFsync is true (explicit record / core_edit); session_bind passes false.
func Append(lockPath, outboxPath string, op Op, doFsync bool) error {
	if op.V == 0 {
		op.V = EnvelopeVersion
	}
	if op.OpID == "" {
		return fmt.Errorf("outbox op missing op_id")
	}
	if op.Kind == "" {
		return fmt.Errorf("outbox op missing kind")
	}
	line, err := json.Marshal(op)
	if err != nil {
		return fmt.Errorf("marshal outbox op: %w", err)
	}
	line = append(line, '\n')

	fl, err := lock.AcquireExclusive(lockPath)
	if err != nil {
		return err
	}
	defer fl.Close()

	if err := os.MkdirAll(filepath.Dir(outboxPath), 0o700); err != nil {
		return fmt.Errorf("mkdir outbox dir: %w", err)
	}
	f, err := os.OpenFile(outboxPath, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return fmt.Errorf("open outbox for append: %w", err)
	}
	fi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return fmt.Errorf("stat outbox for append: %w", err)
	}
	if fi.Size() > 0 {
		var last [1]byte
		if _, err := f.ReadAt(last[:], fi.Size()-1); err != nil {
			_ = f.Close()
			return fmt.Errorf("read outbox tail: %w", err)
		}
		if last[0] != '\n' {
			line = append([]byte{'\n'}, line...)
		}
	}
	if _, err := f.Seek(0, io.SeekEnd); err != nil {
		_ = f.Close()
		return fmt.Errorf("seek outbox end: %w", err)
	}
	if _, err := f.Write(line); err != nil {
		_ = f.Close()
		return fmt.Errorf("write outbox op: %w", err)
	}
	if doFsync {
		if err := f.Sync(); err != nil {
			_ = f.Close()
			return fmt.Errorf("fsync outbox: %w", err)
		}
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close outbox: %w", err)
	}
	return nil
}

// Prune removes operations that have reached a terminal status (applied or rejected) in processed_ops,
// quarantining any corrupt lines into outbox.corrupt.jsonl (0600) before rewriting outbox.jsonl.
// Runs under outbox.lock and atomically replaces outbox.jsonl using temp file + fsync + os.Rename.
func Prune(lockPath, outboxPath string, processed map[string]ProcessedEntry, onRejected func(Op, ProcessedEntry)) (removed int, remaining int, err error) {
	if len(processed) == 0 {
		ops, corrupt, rerr := readAllWithCorrupt(outboxPath)
		if rerr != nil || len(corrupt) == 0 {
			return 0, len(ops), rerr
		}
	}

	fl, err := lock.AcquireExclusive(lockPath)
	if err != nil {
		return 0, 0, err
	}
	defer fl.Close()

	ops, corrupt, err := readAllWithCorrupt(outboxPath)
	if err != nil {
		return 0, 0, err
	}
	if len(ops) == 0 && len(corrupt) == 0 {
		return 0, 0, nil
	}

	kept := make([]Op, 0, len(ops))
	for _, op := range ops {
		if entry, done := processed[op.OpID]; done {
			removed++
			if entry.Status == "rejected" && onRejected != nil {
				onRejected(op, entry)
			}
			continue
		}
		kept = append(kept, op)
	}
	if removed == 0 && len(corrupt) == 0 {
		return 0, len(ops), nil
	}

	dir := filepath.Dir(outboxPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, 0, fmt.Errorf("mkdir outbox dir: %w", err)
	}
	if len(corrupt) > 0 {
		corruptPath := filepath.Join(dir, "outbox.corrupt.jsonl")
		cf, cerr := os.OpenFile(corruptPath, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if cerr != nil {
			return 0, 0, fmt.Errorf("open corrupt outbox quarantine: %w", cerr)
		}
		for _, raw := range corrupt {
			if _, werr := cf.Write(append(slices.Clone(raw), '\n')); werr != nil {
				_ = cf.Close()
				return 0, 0, fmt.Errorf("write corrupt outbox quarantine: %w", werr)
			}
		}
		if cerr := cf.Sync(); cerr != nil {
			_ = cf.Close()
			return 0, 0, fmt.Errorf("fsync corrupt outbox quarantine: %w", cerr)
		}
		if cerr := cf.Close(); cerr != nil {
			return 0, 0, fmt.Errorf("close corrupt outbox quarantine: %w", cerr)
		}
	}

	tmp, err := os.CreateTemp(dir, "outbox-*.jsonl.tmp")
	if err != nil {
		return 0, 0, fmt.Errorf("create temp outbox: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return 0, 0, err
	}
	for _, op := range kept {
		line, merr := json.Marshal(op)
		if merr != nil {
			_ = tmp.Close()
			return 0, 0, merr
		}
		line = append(line, '\n')
		if _, werr := tmp.Write(line); werr != nil {
			_ = tmp.Close()
			return 0, 0, werr
		}
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return 0, 0, fmt.Errorf("fsync temp outbox: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return 0, 0, err
	}
	if err := os.Rename(tmpName, outboxPath); err != nil {
		return 0, 0, fmt.Errorf("rename pruned outbox: %w", err)
	}
	cleanup = false
	return removed, len(kept), nil
}
