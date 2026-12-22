package compile_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/record"
	"github.com/Hebi8/hebi8-spine/internal/source"
)

// Keep the descriptive labels of the legacy fixtures while exercising the
// actual 96-bit operation ID wire format.
func fixtureID(label string) string {
	h := sha256.Sum256([]byte(label))
	return fmt.Sprintf("op_%x", h[:12])
}

func fixtureCaller() *outbox.Caller {
	return &outbox.Caller{Scope: "repo:acme/sync-bus", Domain: "work", PersonaMode: "interactive", VisibleDomains: []string{"work"}}
}

func jsonText(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Append a distinct native record call after the fixture's original turns.
// This helper does not search for quotes or choose a session on their behalf.
func addRecordCall(t *testing.T, paths config.Paths, fs *fakeSource, label, key string) {
	t.Helper()
	items, err := outbox.ReadInbox(paths.InboxDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range items {
		op := item.Op
		if op.OpID != fixtureID(label) {
			continue
		}
		var a record.Request
		if err := json.Unmarshal(op.Payload, &a); err != nil {
			t.Fatal(err)
		}
		a.Action = op.Kind
		a.HumanQuote = op.HumanQuote
		var raw struct {
			Authority      string   `json:"authority_anchor"`
			Resolution     string   `json:"resolution_anchor"`
			Anchor         string   `json:"anchor"`
			Anchors        []string `json:"anchors"`
			ScopeInferred  bool     `json:"scope_inferred"`
			DomainInferred bool     `json:"domain_inferred"`
		}
		if err := json.Unmarshal(op.Payload, &raw); err != nil {
			t.Fatal(err)
		}
		anchor := raw.Authority
		if anchor == "" {
			anchor = raw.Resolution
		}
		if anchor == "" {
			anchor = raw.Anchor
		}
		if anchor == "" && len(raw.Anchors) > 0 {
			anchor = raw.Anchors[0]
		}
		scope, domain := a.Scope, a.Domain
		if scope == "" {
			scope = "workspace:general"
		}
		if domain == "" {
			domain = "work"
		}
		if raw.ScopeInferred {
			a.Scope = ""
		}
		if raw.DomainInferred {
			a.Domain = ""
		}
		result := map[string]any{"op_id": op.OpID, "action": op.Kind, "scope": scope, "domain": domain, "anchor": anchor, "pending_verify": true}
		call := source.ToolCall{Tool: "mcp__test__h8s_record", Input: jsonText(t, a), Output: jsonText(t, result)}
		path := op.NodeID + "/" + key
		ms := fs.messages[path]
		if len(ms) == 0 {
			t.Fatalf("missing source fixture %s", path)
		}
		last := ms[len(ms)-1]
		fs.messages[path] = append(ms, source.RawMessage{ID: last.ID + 1, Seq: last.Seq + 1, Time: op.CreatedAt, Role: "assistant", Calls: []source.ToolCall{call}, Anchor: source.FormatH8CAnchor("desk", op.NodeID, key, last.ID+1)})
		for i, c := range fs.candidates {
			if c.Ref.NodeID == op.NodeID && c.Ref.SessionKey == key {
				fs.candidates[i].MessageCount = int64(len(ms) + 1)
				return
			}
		}
		fs.candidates = append(fs.candidates, source.SessionCandidate{Ref: source.SessionRef{NodeID: op.NodeID, NodeName: "desk", SourceID: "h8c", SessionKey: key}, UpdatedAtMs: op.CreatedAt, MessageCount: int64(len(ms) + 1)})
		return
	}
	t.Fatalf("missing inbox fixture %q", label)
}
