package compile_test

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/record"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

const (
	compileNow     = int64(1796550000000)
	emptyIteration = `{"thread_updates":[],"new_threads":[],"core_edits":[],"mark_upgrades":[],"proposals":[]}`
)

func newCompileEnv(t *testing.T, opts ...spinetest.Option) *spinetest.Env {
	t.Helper()
	env := spinetest.NewEnv(t, opts...)
	env.Config.EnvelopeRules.AgentMessageRegexes = []string{`^\[AgentRelay\]`}
	return env
}

// Keep descriptive fixture labels while exercising the 96-bit operation ID wire format.
func fixtureID(label string) string {
	h := sha256.Sum256([]byte(label))
	return fmt.Sprintf("op_%x", h[:12])
}

func fixtureCaller() *outbox.Caller {
	return &outbox.Caller{
		Scope:          "repo:acme/sync-bus",
		Domain:         "work",
		PersonaMode:    "interactive",
		VisibleDomains: []string{"work"},
	}
}

func jsonText(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func h8cMsg(key string, id, seq, timeMs int64, role, text string) source.RawMessage {
	return source.RawMessage{
		ID:     id,
		Seq:    seq,
		Role:   role,
		Time:   timeMs,
		Text:   text,
		Anchor: fmt.Sprintf("h8c://desk/%s#id%d", key, id),
	}
}

func addSessionCandidate(fs *spinetest.FakeSource, cand source.SessionCandidate, msgs ...source.RawMessage) {
	fs.Mu.Lock()
	defer fs.Mu.Unlock()
	if cand.Ref.SourceID == "" {
		cand.Ref.SourceID = fs.ID
	}
	if cand.Ref.NodeName == "" {
		cand.Ref.NodeName = "desk"
	}
	if cand.MessageCount == 0 {
		cand.MessageCount = int64(len(msgs))
	}
	fs.Candidates = append(fs.Candidates, cand)
	key := cand.Ref.SessionKey
	if cand.Ref.NodeID != "" {
		key = cand.Ref.NodeID + "/" + cand.Ref.SessionKey
	}
	fs.Messages[key] = append([]source.RawMessage(nil), msgs...)
}

func addQuickSession(fs *spinetest.FakeSource, key string, count int) []source.RawMessage {
	msgs := make([]source.RawMessage, count)
	for i := range count {
		msgs[i] = h8cMsg(key, int64(i+1), int64(i), compileNow-100, "user", "好")
	}
	fs.AddSession("n01", "desk", key, compileNow-100, msgs...)
	return fs.Messages["n01/"+key]
}

// Append a distinct native record call after the fixture's original turns.
// This helper does not search for quotes or choose a session on their behalf.
func addRecordCall(t *testing.T, paths config.Paths, fs *spinetest.FakeSource, label, key string) {
	t.Helper()
	items, err := outbox.ReadInbox(paths.InboxDir())
	if err != nil {
		t.Fatal(err)
	}
	wantID := fixtureID(label)
	for _, item := range items {
		op := item.Op
		if op.OpID != wantID {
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
		result := map[string]any{
			"op_id":          op.OpID,
			"action":         op.Kind,
			"scope":          scope,
			"domain":         domain,
			"anchor":         anchor,
			"pending_verify": true,
		}
		call := source.ToolCall{
			Tool:   "mcp__test__h8s_record",
			Input:  jsonText(t, a),
			Output: jsonText(t, result),
		}
		path := op.NodeID + "/" + key
		fs.Mu.Lock()
		ms := fs.Messages[path]
		if len(ms) == 0 {
			fs.Mu.Unlock()
			t.Fatalf("missing source fixture %s", path)
		}
		last := ms[len(ms)-1]
		fs.Messages[path] = append(ms, source.RawMessage{
			ID:     last.ID + 1,
			Seq:    last.Seq + 1,
			Time:   op.CreatedAt,
			Role:   "assistant",
			Calls:  []source.ToolCall{call},
			Anchor: source.FormatH8CAnchor("desk", op.NodeID, key, last.ID+1),
		})
		updated := false
		for i, c := range fs.Candidates {
			if c.Ref.NodeID == op.NodeID && c.Ref.SessionKey == key {
				fs.Candidates[i].MessageCount = int64(len(ms) + 1)
				updated = true
				break
			}
		}
		if !updated {
			fs.Candidates = append(fs.Candidates, source.SessionCandidate{
				Ref:          source.SessionRef{NodeID: op.NodeID, NodeName: "desk", SourceID: "h8c", SessionKey: key},
				UpdatedAtMs:  op.CreatedAt,
				MessageCount: int64(len(ms) + 1),
			})
		}
		fs.Mu.Unlock()
		return
	}
	t.Fatalf("missing inbox fixture %q", label)
}

func seedSessionBindings(t *testing.T, env *spinetest.Env, bindings ...store.SessionBindingInput) {
	t.Helper()
	env.Seed(func(tx *sql.Tx) {
		for _, b := range bindings {
			if b.NodeName == "" {
				b.NodeName = "desk"
			}
			if b.Domain == "" {
				b.Domain = "work"
			}
			if b.PersonaMode == "" {
				b.PersonaMode = "interactive"
			}
			if err := store.UpsertSessionBinding(t.Context(), tx, env.Config, b); err != nil {
				t.Fatal(err)
			}
		}
	})
}

func writeInboxOp(t *testing.T, env *spinetest.Env, op outbox.Op, recvAt int64) {
	t.Helper()
	if op.V == 0 {
		op.V = 1
	}
	if recvAt == 0 {
		recvAt = op.CreatedAt
	}
	if _, err := outbox.WriteInboxOp(env.Paths.InboxDir(), op, recvAt); err != nil {
		t.Fatal(err)
	}
}

func enqueueRuleOp(t *testing.T, env *spinetest.Env, op outbox.Op, p outbox.RulePayload, recvAt int64) {
	t.Helper()
	if op.Kind == "" {
		op.Kind = outbox.KindRule
	}
	if op.Origin == "" {
		op.Origin = outbox.OriginMCP
	}
	if p.Domain == "" {
		p.Domain = "work"
	}
	if p.Category == "" {
		p.Category = "preference"
	}
	if p.ScopeFilter == "" {
		p.ScopeFilter = "*"
	}
	if p.DecidedAt == 0 {
		p.DecidedAt = op.CreatedAt
	}
	if p.AuthorityAnchor == "" && op.SessionKey != "" {
		p.AuthorityAnchor = fmt.Sprintf("h8c://desk/%s@t%d", op.SessionKey, op.CreatedAt)
	}
	raw, err := outbox.MarshalPayload(p)
	if err != nil {
		t.Fatal(err)
	}
	op.Payload = raw
	writeInboxOp(t, env, op, recvAt)
}

func enqueueNoteOp(t *testing.T, env *spinetest.Env, op outbox.Op, p outbox.NotePayload, recvAt int64) {
	t.Helper()
	if op.Kind == "" {
		op.Kind = outbox.KindNote
	}
	if op.Origin == "" {
		op.Origin = outbox.OriginMCP
	}
	if p.OccurredAt == 0 {
		p.OccurredAt = op.CreatedAt
	}
	if p.Scope == "" {
		p.Scope = "repo:acme/sync-bus"
	}
	if p.Domain == "" {
		p.Domain = "work"
	}
	if p.Kind == "" {
		p.Kind = "decision"
	}
	if p.StatusTag == "" {
		p.StatusTag = "decided"
	}
	if p.ActorKind == "" {
		p.ActorKind = "main_agent"
	}
	if p.HumanQuote == "" && op.HumanQuote != "" {
		p.HumanQuote = op.HumanQuote
	}
	if len(p.Anchors) == 0 && op.SessionKey != "" {
		pending := fmt.Sprintf("h8c://desk/%s@t%d", op.SessionKey, op.CreatedAt)
		p.Anchors = []string{pending}
		if p.StatusTag == "decided" && p.AuthorityAnchor == "" {
			p.AuthorityAnchor = pending
		}
	}
	raw, err := outbox.MarshalPayload(p)
	if err != nil {
		t.Fatal(err)
	}
	op.Payload = raw
	writeInboxOp(t, env, op, recvAt)
}

func enqueueBindOp(t *testing.T, env *spinetest.Env, opID string, p outbox.SessionBindPayload, recvAt int64) {
	t.Helper()
	if p.NodeName == "" {
		p.NodeName = "desk"
	}
	raw, err := outbox.MarshalPayload(p)
	if err != nil {
		t.Fatal(err)
	}
	writeInboxOp(t, env, outbox.Op{
		V:          1,
		OpID:       opID,
		Kind:       outbox.KindSessionBind,
		Origin:     outbox.OriginHook,
		NodeID:     p.NodeID,
		SessionKey: p.SessionKey,
		CreatedAt:  p.BoundAt,
		Payload:    raw,
	}, recvAt)
}

func enqueueProposalOp(t *testing.T, env *spinetest.Env, op outbox.Op, p outbox.ProposalPayload, recvAt int64) {
	t.Helper()
	if op.Kind == "" {
		op.Kind = outbox.KindProposal
	}
	if op.Origin == "" {
		op.Origin = outbox.OriginMCP
	}
	if p.ResolvedAt == 0 {
		p.ResolvedAt = op.CreatedAt
	}
	if p.ResolutionAnchor == "" && op.SessionKey != "" {
		p.ResolutionAnchor = fmt.Sprintf("h8c://desk/%s@t%d", op.SessionKey, op.CreatedAt)
	}
	raw, err := outbox.MarshalPayload(p)
	if err != nil {
		t.Fatal(err)
	}
	op.Payload = raw
	writeInboxOp(t, env, op, recvAt)
}

func querySlotRule(t *testing.T, env *spinetest.Env, slotKey string) string {
	t.Helper()
	var auth string
	env.WithWriter(func(w *store.Writer) {
		if err := w.DB().QueryRowContext(t.Context(), `SELECT authority_anchor FROM slot_rules WHERE slot_key = ?`, slotKey).Scan(&auth); err != nil {
			t.Fatalf("query slot_rule %s: %v", slotKey, err)
		}
	})
	return auth
}

func queryProcessedOp(t *testing.T, env *spinetest.Env, opID string) (status, reason string) {
	t.Helper()
	env.WithWriter(func(w *store.Writer) {
		if err := w.DB().QueryRowContext(t.Context(), `SELECT status, reason FROM processed_ops WHERE op_id = ?`, opID).Scan(&status, &reason); err != nil {
			t.Fatalf("query processed_ops %s: %v", opID, err)
		}
	})
	return status, reason
}

func queryEventNote(t *testing.T, env *spinetest.Env, title string) (scope, domain, quote, anchors, auth string) {
	t.Helper()
	env.WithWriter(func(w *store.Writer) {
		if err := w.DB().QueryRowContext(t.Context(),
			`SELECT scope, domain, human_quote, anchors_json, COALESCE(authority_anchor, '') FROM event_notes WHERE title = ?`,
			title).Scan(&scope, &domain, &quote, &anchors, &auth); err != nil {
			t.Fatalf("query event_note %s: %v", title, err)
		}
	})
	return scope, domain, quote, anchors, auth
}

func execSeed(t *testing.T, tx *sql.Tx, query string, args ...any) {
	t.Helper()
	if _, err := tx.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}

func checkRow(t *testing.T, db *sql.DB, query string, want ...string) {
	t.Helper()
	got := make([]string, len(want))
	dest := make([]any, len(want))
	for i := range got {
		dest[i] = &got[i]
	}
	if err := db.QueryRowContext(t.Context(), query).Scan(dest...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	if !slices.Equal(got, want) {
		t.Errorf("%s: got %q, want %q", query, got, want)
	}
}

func seedNotes(t *testing.T, tx *sql.Tx, cfg *config.Config, count int) {
	t.Helper()
	for i := range count {
		occurred := compileNow - int64(i+1)*86400000
		day := time.UnixMilli(occurred).UTC().Format("20060102")
		anchor := fmt.Sprintf("h8c://desk/codex:sample#id%d", i+1)
		_, err := store.InsertEventNote(t.Context(), tx, cfg, store.EventNoteInput{
			ID: fmt.Sprintf("n_%s_%d", day, i+1), OccurredAt: occurred, SealedAt: compileNow - 100 - int64(i),
			Scope: "repo:example/demo", Domain: "work", ActorKind: "human", Kind: "decision", StatusTag: "decided",
			Title: "test", Decision: "decision", AuthorityAnchor: anchor, Anchors: []string{anchor},
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func seedRedirects(t *testing.T, tx *sql.Tx, count int) {
	t.Helper()
	for i := range count {
		execSeed(t, tx, `INSERT INTO episodes(source_id,node_id,session_key,first_seq,last_seq,first_msg_id,last_msg_id,scope,domain,mode,status,has_human_redirect,occurred_at,updated_at)
VALUES ('h8c','n01',?,0,1,1,2,'repo:example/demo','work','interactive','compiled',1,?,?)`, fmt.Sprintf("codex:redirect-%d", i), compileNow-100, compileNow-10)
	}
}

func seedFriction(t *testing.T, tx *sql.Tx, cfg *config.Config, hits int) {
	t.Helper()
	if _, err := store.UpsertMark(t.Context(), tx, cfg, store.MarkInput{
		TriggerKey: "mech:retry", MatchTokens: "retry,timeout", Valence: -0.75,
		Lesson: "check retry count", IsSelfFriction: true, HitCount: hits,
		LastHitAt: compileNow - 5, Anchors: []string{"legacy://archive#L1"},
	}); err != nil {
		t.Fatal(err)
	}
}

func seedRejection(t *testing.T, tx *sql.Tx, key string, age int64) {
	t.Helper()
	execSeed(t, tx, `INSERT INTO proposals(id,domain,kind,reason,target_key,summary,anchors_json,status,created_at,resolved_at)
 VALUES ('p_reject','work','manual_tune','self_friction',?,'declined','["legacy://archive#L1"]','rejected',?,?)`, key, compileNow-age-10, compileNow-age)
}

func compileLog(t *testing.T, paths config.Paths) string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(paths.LogsDir(), "compile-*.jsonl"))
	if err != nil || len(files) != 1 {
		t.Fatalf("log files: %v, err %v", files, err)
	}
	b, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func iterationGroup(group, items string) string {
	return strings.Replace(emptyIteration, `"`+group+`":[]`, `"`+group+`":`+items, 1)
}

func iterationGenerator(t *testing.T, body string) *spinetest.FakeGenerator {
	t.Helper()
	return &spinetest.FakeGenerator{Fn: func(req llm.Request) (llm.Response, error) {
		if req.TaskName != "iterate_subject" {
			t.Fatalf("unexpected model task %s", req.TaskName)
		}
		return llm.Response{RawJSON: []byte(body), ModelID: "test-compiler"}, nil
	}}
}

func runIteration(t *testing.T, env *spinetest.Env, gen *spinetest.FakeGenerator, now int64) compile.Result {
	t.Helper()
	res, err := compile.Run(t.Context(), env.Paths, env.Config, compile.Options{
		Reader:    spinetest.NewFakeSource(),
		Generator: gen,
		NowMs:     now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return res
}
