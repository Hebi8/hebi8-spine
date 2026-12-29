package hook_test

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/hook"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/spinetest"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

func seedDualBeatFixture(t *testing.T) (*spinetest.Env, string, time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	env := spinetest.NewEnv(t,
		spinetest.WithRoot("保持直接判断。"),
		spinetest.WithNode("abcdef0123456789", "desk"),
		spinetest.WithNowMs(nowMs),
	)
	repoDir := env.MakeGitRepo("sync-bus", "acme/sync-bus")
	env.SeedAndExport(func(tx *sql.Tx) {
		ctx := t.Context()
		notes := []store.EventNoteInput{
			{
				ID: "n_recent_1", OccurredAt: nowMs - 1000, SealedAt: nowMs, Domain: "work", Scope: "repo:acme/sync-bus",
				ActorKind: "human", StatusTag: "decided", Kind: "decision",
				Title: "最新常规记录一", Decision: "常规构建与测试记录一", Premise: "默认",
				AuthorityAnchor: "h8c://desk/codex:r1#id1", Anchors: []string{"h8c://desk/codex:r1#id1"},
			},
			{
				ID: "n_sqlite_deep", OccurredAt: nowMs - 20*86400000, SealedAt: nowMs, Domain: "work", Scope: "repo:acme/sync-bus",
				ActorKind: "human", StatusTag: "decided", Kind: "decision",
				Title: "SQLite 读写隔离", Decision: "在 pkg/spine/reader.go 中严格使用 mode=ro&immutable=1 与 busy_timeout", Premise: "纯 Go 零 CGO",
				AuthorityAnchor: "h8c://desk/codex:r2#id9", Anchors: []string{"h8c://desk/codex:r2#id9"},
			},
			{
				ID: "n_oauth_cross", OccurredAt: nowMs - 10*86400000, SealedAt: nowMs, Domain: "work", Scope: "repo:acme/auth-svc",
				ActorKind: "human", StatusTag: "decided", Kind: "decision",
				Title: "OAuth PKCE 轮换", Decision: "internal/remotemcp/oauth.go 强制 S256 并在重放刷新令牌时撤销授权", Premise: "公网 MCP",
				AuthorityAnchor: "h8c://desk/codex:r3#id4", Anchors: []string{"h8c://desk/codex:r3#id4"},
			},
		}
		for _, n := range notes {
			if _, err := store.InsertEventNote(ctx, tx, env.Config, n); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 9 {
			if _, err := store.InsertEventNote(ctx, tx, env.Config, store.EventNoteInput{
				OccurredAt: nowMs - int64(i+2)*3600000, SealedAt: nowMs, Domain: "work", Scope: "repo:acme/sync-bus",
				ActorKind: "human", StatusTag: "decided", Kind: "decision",
				Title: "里程碑记录", Decision: "阶段性工程推进记录",
				AuthorityAnchor: "h8c://desk/codex:pad#id1", Anchors: []string{"h8c://desk/codex:pad#id1"},
			}); err != nil {
				t.Fatal(err)
			}
		}
	})
	return env, repoDir, now
}

func TestDeclarativeWorkerRegexAndEpochIntent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env, repoDir, now := seedDualBeatFixture(t)
	env.Config.EnvelopeRules.WorkerFirstMessageRegex = `(?m)^Delegated Child Context:`
	reader := env.Reader()

	// 1. Prompt matching WorkerFirstMessageRegex downgrades to worker mode, while H8S_MODE overrides it.
	var out1 bytes.Buffer
	res1, err := hook.Run(ctx, env.Paths, env.Config, reader, hook.Options{
		Host:             hook.HostClaude,
		Stdin:            strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"w1","cwd":"` + repoDir + `","prompt":"Delegated Child Context:\nFix pkg/spine/reader.go busy_timeout"}`),
		Stdout:           &out1,
		Getenv:           emptyEnv,
		Now:              now,
		DisableSpawnSync: true,
	})
	if err != nil || res1.PersonaMode != "worker" {
		t.Fatalf("expected worker from WorkerFirstMessageRegex: res=%+v err=%v", res1, err)
	}
	if !strings.Contains(out1.String(), `mode=\"worker\"`) && !strings.Contains(out1.String(), `mode="worker"`) {
		t.Fatalf("expected worker XML envelope: %s", out1.String())
	}
	if !strings.Contains(out1.String(), "n_sqlite_deep") {
		t.Fatalf("expected epoch intent ranking to surface n_sqlite_deep in L1: %s", out1.String())
	}

	// Verify EpochShownIDs persisted to recent_sessions.json.
	recent, err := outbox.ReadRecentSessions(env.Paths.RecentSessionsFile())
	if err != nil || len(recent) == 0 || !slices.Contains(recent[0].EpochShownIDs, "n_sqlite_deep") {
		t.Fatalf("expected EpochShownIDs persisted with n_sqlite_deep, got %+v err=%v", recent, err)
	}

	// 2. Transcript head matching WorkerFirstMessageRegex also classifies as worker.
	txPath := filepath.Join(t.TempDir(), "transcript.jsonl")
	if err := os.WriteFile(txPath, []byte(`{"type":"USER_INPUT","content":"Delegated Child Context:\nInspect repo"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out2 bytes.Buffer
	res2, err := hook.Run(ctx, env.Paths, env.Config, reader, hook.Options{
		Host:             hook.HostAntigravity,
		Stdin:            strings.NewReader(`{"hookEventName":"SessionStart","conversationId":"w2","workspacePaths":["` + repoDir + `"],"transcriptPath":"` + txPath + `"}`),
		Stdout:           &out2,
		Getenv:           emptyEnv,
		Now:              now,
		DisableSpawnSync: true,
	})
	if err != nil || res2.PersonaMode != "worker" {
		t.Fatalf("expected worker from transcript head regex: res=%+v err=%v", res2, err)
	}

	// 3. Explicit H8S_MODE=interactive beats WorkerFirstMessageRegex.
	var out3 bytes.Buffer
	res3, err := hook.Run(ctx, env.Paths, env.Config, reader, hook.Options{
		Host:             hook.HostAntigravity,
		Stdin:            strings.NewReader(`{"hookEventName":"SessionStart","conversationId":"w3","workspacePaths":["` + repoDir + `"],"transcriptPath":"` + txPath + `"}`),
		Stdout:           &out3,
		Getenv:           envWith("H8S_MODE", "interactive"),
		Now:              now,
		DisableSpawnSync: true,
	})
	if err != nil || res3.PersonaMode != "interactive" {
		t.Fatalf("expected H8S_MODE=interactive to override regex: res=%+v err=%v", res3, err)
	}
}

func TestAntigravityPreInvocationCheckpointAndVolatileTail(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env, repoDir, now := seedDualBeatFixture(t)
	reader := env.Reader()

	txPath := filepath.Join(t.TempDir(), "transcript.jsonl")
	bigPad := strings.Repeat("x", 96*1024)
	writeTranscript := func(lines ...string) {
		t.Helper()
		if err := os.WriteFile(txPath, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// 1. SessionStart seeds EpochShownIDs without n_oauth_cross (different scope) or n_sqlite_deep (pushed to radar).
	var startOut bytes.Buffer
	if _, err := hook.Run(ctx, env.Paths, env.Config, reader, hook.Options{
		Host:             hook.HostAntigravity,
		Stdin:            strings.NewReader(`{"hookEventName":"SessionStart","conversationId":"conv-1","workspacePaths":["` + repoDir + `"]}`),
		Stdout:           &startOut,
		Getenv:           emptyEnv,
		Now:              now,
		DisableSpawnSync: true,
	}); err != nil {
		t.Fatal(err)
	}

	// Transcript has initial SYSTEM_MESSAGE with <spine_context>, a >96KB tool line, and a CANCELLED checkpoint.
	writeTranscript(
		`{"step_index":0,"type":"USER_INPUT","status":"DONE","content":"hello"}`,
		`{"step_index":1,"type":"SYSTEM_MESSAGE","status":"DONE","content":"<spine_context profile=\"companion\" mode=\"interactive\">ok</spine_context>"}`,
		`{"step_index":2,"type":"GENERIC","status":"DONE","content":"`+bigPad+`"}`,
		`{"step_index":3,"type":"CHECKPOINT","status":"CANCELLED","content":"aborted compaction"}`,
	)

	// 2. PreInvocation with routine prompt -> {}\n (cancelled checkpoint ignored, routine prompt suppressed).
	var outRoutine bytes.Buffer
	if _, err := hook.Run(ctx, env.Paths, env.Config, reader, hook.Options{
		Host:             hook.HostAntigravity,
		Stdin:            strings.NewReader(`{"hookEventName":"PreInvocation","conversationId":"conv-1","workspacePaths":["` + repoDir + `"],"transcriptPath":"` + txPath + `","lastUserInput":"好的，跑一下测试","invocationNum":0}`),
		Stdout:           &outRoutine,
		Getenv:           emptyEnv,
		Now:              now.Add(time.Minute),
		DisableSpawnSync: true,
	}); err != nil || outRoutine.String() != "{}\n" {
		t.Fatalf("expected {}\n for routine PreInvocation, got %q err=%v", outRoutine.String(), err)
	}

	// 3. PreInvocation with cross-topic high-confidence prompt -> ephemeralMessage + appended EpochShownIDs.
	var outTail bytes.Buffer
	if _, err := hook.Run(ctx, env.Paths, env.Config, reader, hook.Options{
		Host:             hook.HostAntigravity,
		Stdin:            strings.NewReader(`{"hookEventName":"PreInvocation","conversationId":"conv-1","workspacePaths":["` + repoDir + `"],"transcriptPath":"` + txPath + `","lastUserInput":"inspect internal/remotemcp/oauth.go","invocationNum":0}`),
		Stdout:           &outTail,
		Getenv:           emptyEnv,
		Now:              now.Add(2 * time.Minute),
		DisableSpawnSync: true,
	}); err != nil {
		t.Fatal(err)
	}
	var eph struct {
		InjectSteps []struct {
			EphemeralMessage string `json:"ephemeralMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal(outTail.Bytes(), &eph); err != nil || len(eph.InjectSteps) != 1 || !strings.Contains(eph.InjectSteps[0].EphemeralMessage, "id=n_oauth_cross") {
		t.Fatalf("expected ephemeralMessage with n_oauth_cross, got %s (err=%v)", outTail.String(), err)
	}

	// 4. Repeat same prompt -> already in EpochShownIDs -> {}\n.
	var outRepeat bytes.Buffer
	if _, err := hook.Run(ctx, env.Paths, env.Config, reader, hook.Options{
		Host:             hook.HostAntigravity,
		Stdin:            strings.NewReader(`{"hookEventName":"PreInvocation","conversationId":"conv-1","workspacePaths":["` + repoDir + `"],"transcriptPath":"` + txPath + `","lastUserInput":"inspect internal/remotemcp/oauth.go","invocationNum":0}`),
		Stdout:           &outRepeat,
		Getenv:           emptyEnv,
		Now:              now.Add(3 * time.Minute),
		DisableSpawnSync: true,
	}); err != nil || outRepeat.String() != "{}\n" {
		t.Fatalf("expected {}\n after EpochShownIDs dedup, got %q err=%v", outRepeat.String(), err)
	}

	// 5. Mid-turn tool call invocation (invocationNum > 0) without checkpoint -> {}\n even on unseen topic.
	var outSubInv bytes.Buffer
	if _, err := hook.Run(ctx, env.Paths, env.Config, reader, hook.Options{
		Host:             hook.HostAntigravity,
		Stdin:            strings.NewReader(`{"hookEventName":"PreInvocation","conversationId":"conv-1","workspacePaths":["` + repoDir + `"],"transcriptPath":"` + txPath + `","lastUserInput":"fix pkg/spine/reader.go","invocationNum":2}`),
		Stdout:           &outSubInv,
		Getenv:           emptyEnv,
		Now:              now.Add(4 * time.Minute),
		DisableSpawnSync: true,
	}); err != nil || outSubInv.String() != "{}\n" {
		t.Fatalf("expected {}\n on invocationNum>0 without checkpoint, got %q err=%v", outSubInv.String(), err)
	}

	// 6. Done CHECKPOINT after last <spine_context> -> full <spine_context> systemMessage re-ranked by checkpoint + lastUserInput, resetting EpochShownIDs.
	writeTranscript(
		`{"step_index":0,"type":"USER_INPUT","status":"DONE","content":"hello"}`,
		`{"step_index":1,"type":"SYSTEM_MESSAGE","status":"DONE","content":"<spine_context profile=\"companion\" mode=\"interactive\">old</spine_context>"}`,
		`{"step_index":2,"type":"CHECKPOINT","status":"DONE","content":"Compacted session working on pkg/spine/reader.go busy_timeout"}`,
	)
	var outCP bytes.Buffer
	if _, err := hook.Run(ctx, env.Paths, env.Config, reader, hook.Options{
		Host:             hook.HostAntigravity,
		Stdin:            strings.NewReader(`{"hookEventName":"PreInvocation","conversationId":"conv-1","workspacePaths":["` + repoDir + `"],"transcriptPath":"` + txPath + `","lastUserInput":"continue","invocationNum":2}`),
		Stdout:           &outCP,
		Getenv:           emptyEnv,
		Now:              now.Add(5 * time.Minute),
		DisableSpawnSync: true,
	}); err != nil {
		t.Fatal(err)
	}
	var sys struct {
		InjectSteps []struct {
			SystemMessage struct {
				SystemMessage string `json:"systemMessage"`
			} `json:"systemMessage"`
		} `json:"injectSteps"`
	}
	if err := json.Unmarshal(outCP.Bytes(), &sys); err != nil || len(sys.InjectSteps) != 1 || !strings.Contains(sys.InjectSteps[0].SystemMessage.SystemMessage, "n_sqlite_deep") {
		t.Fatalf("expected checkpoint re-render with n_sqlite_deep, got %s (err=%v)", outCP.String(), err)
	}
	recent, _ := outbox.ReadRecentSessions(env.Paths.RecentSessionsFile())
	if len(recent) == 0 || !slices.Contains(recent[0].EpochShownIDs, "n_sqlite_deep") || slices.Contains(recent[0].EpochShownIDs, "n_oauth_cross") {
		t.Fatalf("expected checkpoint reset of EpochShownIDs, got %+v", recent)
	}

	// 6b. After re-injection, a JSON-escaped \u003cspine_context\u003e SYSTEM_MESSAGE after CHECKPOINT must prevent duplicate re-injection.
	writeTranscript(
		`{"step_index":0,"type":"USER_INPUT","status":"DONE","content":"hello"}`,
		`{"step_index":1,"type":"CHECKPOINT","status":"DONE","content":"Compacted session working on pkg/spine/reader.go busy_timeout"}`,
		`{"step_index":2,"type":"SYSTEM_MESSAGE","status":"DONE","content":"\u003cspine_context profile=\"companion\" mode=\"interactive\"\u003efresh\u003c/spine_context\u003e"}`,
	)
	var outAfterEscaped bytes.Buffer
	if _, err := hook.Run(ctx, env.Paths, env.Config, reader, hook.Options{
		Host:             hook.HostAntigravity,
		Stdin:            strings.NewReader(`{"hookEventName":"PreInvocation","conversationId":"conv-1","workspacePaths":["` + repoDir + `"],"transcriptPath":"` + txPath + `","lastUserInput":"continue","invocationNum":0}`),
		Stdout:           &outAfterEscaped,
		Getenv:           emptyEnv,
		Now:              now.Add(6 * time.Minute),
		DisableSpawnSync: true,
	}); err != nil || outAfterEscaped.String() != "{}\n" {
		t.Fatalf("JSON-escaped <spine_context> after CHECKPOINT must suppress duplicate re-injection, got %q err=%v", outAfterEscaped.String(), err)
	}

	// 7. Subagent and personaMode=off emit {}\n on PreInvocation.
	for _, tc := range []struct {
		name  string
		stdin string
		envFn func(string) string
	}{
		{"subagent", `{"hookEventName":"PreInvocation","conversationId":"sub-1","parentConversationId":"conv-1","workspacePaths":["` + repoDir + `"],"transcriptPath":"` + txPath + `"}`, emptyEnv},
		{"off", `{"hookEventName":"PreInvocation","conversationId":"conv-1","workspacePaths":["` + repoDir + `"],"transcriptPath":"` + txPath + `"}`, envWith("H8S_MODE", "off")},
	} {
		var buf bytes.Buffer
		if _, err := hook.Run(ctx, env.Paths, env.Config, reader, hook.Options{
			Host: hook.HostAntigravity, Stdin: strings.NewReader(tc.stdin), Stdout: &buf, Getenv: tc.envFn, Now: now, DisableSpawnSync: true,
		}); err != nil || buf.String() != "{}\n" {
			t.Fatalf("%s PreInvocation expected {}\n, got %q err=%v", tc.name, buf.String(), err)
		}
	}
}

func TestClaudeAndCodexUserPromptSubmitVolatileTail(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env, repoDir, now := seedDualBeatFixture(t)
	reader := env.Reader()

	for _, tc := range []struct {
		host      string
		sessionID string
		emptyWant string
	}{
		{hook.HostClaude, "cl-1", "{}\n"},
		{hook.HostCodex, "cx-1", `{"continue":true,"suppressOutput":true}` + "\n"},
	} {
		// SessionStart seeds EpochShownIDs.
		var startBuf bytes.Buffer
		if _, err := hook.Run(ctx, env.Paths, env.Config, reader, hook.Options{
			Host:             tc.host,
			Stdin:            strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"` + tc.sessionID + `","cwd":"` + repoDir + `"}`),
			Stdout:           &startBuf,
			Getenv:           emptyEnv,
			Now:              now,
			DisableSpawnSync: true,
		}); err != nil {
			t.Fatalf("%s SessionStart: %v", tc.host, err)
		}

		// Off mode returns empty host response.
		var offBuf bytes.Buffer
		if _, err := hook.Run(ctx, env.Paths, env.Config, reader, hook.Options{
			Host:             tc.host,
			Stdin:            strings.NewReader(`{"hook_event_name":"UserPromptSubmit","session_id":"` + tc.sessionID + `","cwd":"` + repoDir + `","prompt":"check internal/remotemcp/oauth.go"}`),
			Stdout:           &offBuf,
			Getenv:           envWith("H8S_MODE", "off"),
			Now:              now,
			DisableSpawnSync: true,
		}); err != nil || offBuf.String() != tc.emptyWant {
			t.Fatalf("%s off UserPromptSubmit = %q want %q (err=%v)", tc.host, offBuf.String(), tc.emptyWant, err)
		}

		// Routine prompt returns empty host response.
		var routineBuf bytes.Buffer
		if _, err := hook.Run(ctx, env.Paths, env.Config, reader, hook.Options{
			Host:             tc.host,
			Stdin:            strings.NewReader(`{"hook_event_name":"UserPromptSubmit","session_id":"` + tc.sessionID + `","cwd":"` + repoDir + `","prompt":"commit it"}`),
			Stdout:           &routineBuf,
			Getenv:           emptyEnv,
			Now:              now,
			DisableSpawnSync: true,
		}); err != nil || routineBuf.String() != tc.emptyWant {
			t.Fatalf("%s routine UserPromptSubmit = %q want %q (err=%v)", tc.host, routineBuf.String(), tc.emptyWant, err)
		}

		// Unseen high-confidence prompt emits <spine_turn_recall> in host envelope and updates EpochShownIDs.
		var hitBuf bytes.Buffer
		if _, err := hook.Run(ctx, env.Paths, env.Config, reader, hook.Options{
			Host:             tc.host,
			Stdin:            strings.NewReader(`{"hook_event_name":"UserPromptSubmit","session_id":"` + tc.sessionID + `","cwd":"` + repoDir + `","prompt":"inspect internal/remotemcp/oauth.go"}`),
			Stdout:           &hitBuf,
			Getenv:           emptyEnv,
			Now:              now.Add(time.Minute),
			DisableSpawnSync: true,
		}); err != nil {
			t.Fatalf("%s hit UserPromptSubmit: %v", tc.host, err)
		}
		var top map[string]any
		if err := json.Unmarshal(hitBuf.Bytes(), &top); err != nil {
			t.Fatalf("%s invalid json: %v (%s)", tc.host, err, hitBuf.String())
		}
		if tc.host == hook.HostCodex && (len(top) != 3 || top["continue"] != true || top["suppressOutput"] != true) {
			t.Fatalf("codex UserPromptSubmit strict schema violation: %+v", top)
		}
		hso := top["hookSpecificOutput"].(map[string]any)
		if hso["hookEventName"] != "UserPromptSubmit" || !strings.Contains(hso["additionalContext"].(string), "<spine_turn_recall>") || !strings.Contains(hso["additionalContext"].(string), "id=n_oauth_cross") {
			t.Fatalf("%s unexpected UserPromptSubmit output: %+v", tc.host, hso)
		}

		// Second identical prompt returns empty response (deduped via EpochShownIDs).
		var dedupBuf bytes.Buffer
		if _, err := hook.Run(ctx, env.Paths, env.Config, reader, hook.Options{
			Host:             tc.host,
			Stdin:            strings.NewReader(`{"hook_event_name":"UserPromptSubmit","session_id":"` + tc.sessionID + `","cwd":"` + repoDir + `","prompt":"inspect internal/remotemcp/oauth.go"}`),
			Stdout:           &dedupBuf,
			Getenv:           emptyEnv,
			Now:              now.Add(2 * time.Minute),
			DisableSpawnSync: true,
		}); err != nil || dedupBuf.String() != tc.emptyWant {
			t.Fatalf("%s dedup UserPromptSubmit = %q want %q (err=%v)", tc.host, dedupBuf.String(), tc.emptyWant, err)
		}
	}
}

func TestCodexNativeRolloutWorkerRegexAndCompactedRerank(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	env, repoDir, now := seedDualBeatFixture(t)
	env.Config.EnvelopeRules.WorkerFirstMessageRegex = `(?m)^Delegated Child Context:`
	reader := env.Reader()

	// Native Codex JSONL rollout: session_meta, multi-part synthetic AGENTS.md + environment_context user item, Turn-1 response_item, and compacted payload.
	txPath := filepath.Join(t.TempDir(), "codex-rollout.jsonl")
	rollout := strings.Join([]string{
		`{"timestamp":"2026-12-28T11:00:00Z","type":"session_meta","payload":{"id":"codex-native-1"}}`,
		`{"timestamp":"2026-12-28T11:00:01Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"# AGENTS.md instructions for /repo\n\n<INSTRUCTIONS>\nFollow repo conventions.\n</INSTRUCTIONS>"},{"type":"input_text","text":"<environment_context>\n  <cwd>/repo</cwd>\n</environment_context>"}]}}`,
		`{"timestamp":"2026-12-28T11:00:02Z","type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"<contract>\nExecution context.\n\nDelegated Child Context:\nImplement initial scaffold\n</contract>"}]}}`,
		`{"timestamp":"2026-12-28T11:30:00Z","type":"compacted","payload":{"message":"Compacted summary: focus on pkg/spine/reader.go busy_timeout read isolation"}}`,
	}, "\n") + "\n"
	if err := os.WriteFile(txPath, []byte(rollout), 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	res, err := hook.Run(ctx, env.Paths, env.Config, reader, hook.Options{
		Host:             hook.HostCodex,
		Stdin:            strings.NewReader(`{"hook_event_name":"SessionStart","source":"compact","session_id":"codex-native-1","cwd":"` + repoDir + `","transcript_path":"` + txPath + `"}`),
		Stdout:           &out,
		Getenv:           emptyEnv,
		Now:              now,
		DisableSpawnSync: true,
	})
	if err != nil {
		t.Fatalf("codex compact SessionStart: %v", err)
	}
	if res.PersonaMode != "worker" {
		t.Fatalf("expected Codex native response_item Turn 1 to trigger worker mode, got %q", res.PersonaMode)
	}

	// Verify n_sqlite_deep was ranked into L1 ShownIDs (not merely L2 radar).
	recent, err := outbox.ReadRecentSessions(env.Paths.RecentSessionsFile())
	if err != nil {
		t.Fatal(err)
	}
	var found *outbox.RecentSession
	for i := range recent {
		if recent[i].SessionKey == "codex:codex-native-1" {
			found = &recent[i]
			break
		}
	}
	if found == nil || !slices.Contains(found.EpochShownIDs, "n_sqlite_deep") {
		t.Fatalf("expected Codex compacted.payload.message to rank n_sqlite_deep into L1 ShownIDs, got %+v", found)
	}
}

func seedMultiTurnReplayFixture(t *testing.T) (*spinetest.Env, string, time.Time) {
	t.Helper()
	now := time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)
	nowMs := now.UnixMilli()
	env := spinetest.NewEnv(t, spinetest.WithRoot("保持直接判断。"), spinetest.WithNode("abcdef0123456789", "desk"), spinetest.WithNowMs(nowMs))
	repoDir := env.MakeGitRepo("sync-bus", "acme/sync-bus")
	env.SeedAndExport(func(tx *sql.Tx) {
		ctx := t.Context()
		if _, err := store.UpsertSlotRule(ctx, tx, env.Config, store.SlotRuleInput{
			SlotKey: "lex:h8c", Domain: "work", Category: "lexicon", ScopeFilter: "*",
			Statement: "h8c=hebi8xc|原片归档", AuthorityAnchor: "h8c://desk/codex:lex#id1", DecidedAt: nowMs - 86400000,
		}); err != nil {
			t.Fatal(err)
		}
		notes := []store.EventNoteInput{
			{ID: "n_oauth_cross", OccurredAt: nowMs - 15*86400000, SealedAt: nowMs, Domain: "work", Scope: "repo:acme/auth-svc", ActorKind: "human", StatusTag: "decided", Kind: "decision", Title: "OAuth PKCE 轮换", Decision: "internal/remotemcp/oauth.go 强制刷新令牌轮换并在重放时撤销授权", AuthorityAnchor: "h8c://desk/codex:r3#id4", Anchors: []string{"h8c://desk/codex:r3#id4"}},
			{ID: "n_pkce_s256", OccurredAt: nowMs - 16*86400000, SealedAt: nowMs, Domain: "work", Scope: "repo:acme/auth-svc", ActorKind: "human", StatusTag: "decided", Kind: "decision", Title: "PKCE 校验算法 S256", Decision: "授权码交换必须使用 S256 校验码并拒绝明文 plain", AuthorityAnchor: "h8c://desk/codex:r4#id2", Anchors: []string{"h8c://desk/codex:r4#id2"}},
			{ID: "n_h8c_tombstone", OccurredAt: nowMs - 18*86400000, SealedAt: nowMs, Domain: "work", Scope: "repo:acme/hebi8xc", ActorKind: "human", StatusTag: "decided", Kind: "decision", Title: "hebi8xc tombstone 清理", Decision: "原片归档执行删除后同步清理 tombstone 记录，避免重复回填", AuthorityAnchor: "h8c://desk/codex:r5#id7", Anchors: []string{"h8c://desk/codex:r5#id7"}},
			{ID: "n_life_private", OccurredAt: nowMs - 2*86400000, SealedAt: nowMs, Domain: "life", Scope: "life:personal", ActorKind: "human", StatusTag: "decided", Kind: "decision", Title: "私人备份计划 oauth.go", Decision: "LIFE_DOMAIN_SECRET_OAUTH internal/remotemcp/oauth.go", AuthorityAnchor: "h8c://desk/codex:life#id1", Anchors: []string{"h8c://desk/codex:life#id1"}},
		}
		for _, n := range notes {
			if _, err := store.InsertEventNote(ctx, tx, env.Config, n); err != nil {
				t.Fatal(err)
			}
		}
		for i := range 28 {
			if _, err := store.InsertEventNote(ctx, tx, env.Config, store.EventNoteInput{
				OccurredAt: nowMs - int64(i+1)*3600000, SealedAt: nowMs, Domain: "work", Scope: "repo:acme/sync-bus",
				ActorKind: "human", StatusTag: "decided", Kind: "decision", Title: "日常里程碑", Decision: "阶段性构建与验证推进记录",
				AuthorityAnchor: "h8c://desk/codex:pad#id1", Anchors: []string{"h8c://desk/codex:pad#id1"},
			}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := store.UpsertMark(ctx, tx, env.Config, store.MarkInput{
			TriggerKey: "mech:sqlite-busy-timeout", MatchTokens: "sqlite,busy_timeout,immutable",
			Valence: -0.9, HitCount: 4, LastHitAt: nowMs - 86400000,
			Lesson: "SQLite 只读连接必须设置 busy_timeout 与 immutable 参数", Anchors: []string{"h8c://desk/codex:m1#id3"},
		}); err != nil {
			t.Fatal(err)
		}
	})
	return env, repoDir, now
}

func runReplayTurn(t *testing.T, env *spinetest.Env, host, sessionID, repoDir, txPath, prompt string, at time.Time) string {
	t.Helper()
	payload := map[string]any{"hook_event_name": "UserPromptSubmit", "session_id": sessionID, "cwd": repoDir, "prompt": prompt}
	if host == hook.HostAntigravity {
		payload = map[string]any{"hookEventName": "PreInvocation", "conversationId": sessionID, "workspacePaths": []string{repoDir}, "transcriptPath": txPath, "lastUserInput": prompt, "invocationNum": 0}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := hook.Run(t.Context(), env.Paths, env.Config, env.Reader(), hook.Options{
		Host: host, Stdin: bytes.NewReader(raw), Stdout: &out, Getenv: emptyEnv, Now: at, DisableSpawnSync: true,
	}); err != nil {
		t.Fatalf("%s turn %q failed: %v", host, prompt, err)
	}
	return out.String()
}

func extractReplayRecall(t *testing.T, host, out string) string {
	t.Helper()
	var top map[string]any
	if err := json.Unmarshal([]byte(out), &top); err != nil {
		t.Fatalf("%s invalid json: %v (%q)", host, err, out)
	}
	if host == hook.HostAntigravity {
		steps, _ := top["injectSteps"].([]any)
		if len(steps) != 1 {
			t.Fatalf("%s expected 1 injectStep, got %s", host, out)
		}
		m, _ := steps[0].(map[string]any)
		s, _ := m["ephemeralMessage"].(string)
		return s
	}
	if host == hook.HostCodex && (len(top) != 3 || top["continue"] != true || top["suppressOutput"] != true) {
		t.Fatalf("codex UserPromptSubmit schema violation: %+v", top)
	}
	hso, _ := top["hookSpecificOutput"].(map[string]any)
	s, _ := hso["additionalContext"].(string)
	return s
}

func TestDualBeatMultiTurnReplaySuppressesNoiseAndDedupesAnchors(t *testing.T) {
	t.Parallel()
	env, repoDir, now := seedMultiTurnReplayFixture(t)
	txPath := filepath.Join(t.TempDir(), "replay-tx.jsonl")
	if err := os.WriteFile(txPath, []byte(`{"step_index":0,"type":"USER_INPUT","status":"DONE","content":"start"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	readShown := func(sessionKey string) []string {
		recent, err := outbox.ReadRecentSessions(env.Paths.RecentSessionsFile())
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recent {
			if r.SessionKey == sessionKey {
				return slices.Clone(r.EpochShownIDs)
			}
		}
		t.Fatalf("missing recent session %s", sessionKey)
		return nil
	}

	noisePrompts := []string{
		"好的",
		"Please run tests and check status",
		"なるほど、ありがとうございます",
		"[界面交互操作] 提交选项\n- 选项 A: 批准",
		"查一下 h8c",
		"[Voice Prewarm Standby]\ninspect internal/remotemcp/oauth.go",
		"<session_fold_opening>internal/remotemcp/oauth.go</session_fold_opening>\n<inbound_message id=\"m1\" />\n[Bus Wakeup · id=9] inspect internal/remotemcp/oauth.go",
		"[来自 system: scheduler] inspect internal/remotemcp/oauth.go",
	}
	anchorTurns := []struct{ name, prompt, wantID string }{
		{"path", "inspect internal/remotemcp/oauth.go", "n_oauth_cross"},
		{"symbol", "verify S256 validation", "n_pkce_s256"},
		{"mark", "check mech:sqlite-busy-timeout", "mark:mech:sqlite-busy-timeout"},
		{"lexicon_domain", "h8c tombstone 清理", "n_h8c_tombstone"},
	}
	hosts := []struct{ host, sessionID, sessionKey, startJSON, emptyWant string }{
		{hook.HostClaude, "rep-cl", "claude-code:rep-cl", `{"hook_event_name":"SessionStart","session_id":"rep-cl","cwd":"` + repoDir + `"}`, "{}\n"},
		{hook.HostCodex, "rep-cx", "codex:rep-cx", `{"hook_event_name":"SessionStart","session_id":"rep-cx","cwd":"` + repoDir + `"}`, `{"continue":true,"suppressOutput":true}` + "\n"},
		{hook.HostAntigravity, "rep-ag", "antigravity:rep-ag", `{"hookEventName":"SessionStart","conversationId":"rep-ag","workspacePaths":["` + repoDir + `"]}`, "{}\n"},
	}
	for _, tc := range hosts {
		var startOut bytes.Buffer
		if _, err := hook.Run(t.Context(), env.Paths, env.Config, env.Reader(), hook.Options{
			Host: tc.host, Stdin: strings.NewReader(tc.startJSON), Stdout: &startOut, Getenv: emptyEnv, Now: now, DisableSpawnSync: true,
		}); err != nil {
			t.Fatalf("%s SessionStart: %v", tc.host, err)
		}
		before := readShown(tc.sessionKey)
		step := 1
		for _, p := range noisePrompts {
			got := runReplayTurn(t, env, tc.host, tc.sessionID, repoDir, txPath, p, now.Add(time.Duration(step)*time.Minute))
			step++
			if got != tc.emptyWant || !slices.Equal(readShown(tc.sessionKey), before) {
				t.Fatalf("%s noise prompt %q = %q (want %q) or mutated EpochShownIDs", tc.host, p, got, tc.emptyWant)
			}
		}
		for _, at := range anchorTurns {
			got := runReplayTurn(t, env, tc.host, tc.sessionID, repoDir, txPath, at.prompt, now.Add(time.Duration(step)*time.Minute))
			step++
			xml := extractReplayRecall(t, tc.host, got)
			if !strings.Contains(xml, "<spine_turn_recall>") || !strings.Contains(xml, "id="+at.wantID) {
				t.Fatalf("%s %s anchor missing id=%s in %q", tc.host, at.name, at.wantID, xml)
			}
			if strings.Contains(xml, "LIFE_DOMAIN_SECRET_OAUTH") || strings.Count(xml, "\n- [") > 3 || !slices.Contains(readShown(tc.sessionKey), at.wantID) {
				t.Fatalf("%s %s anchor violated isolation/cap/persist: %q", tc.host, at.name, xml)
			}
			dup := runReplayTurn(t, env, tc.host, tc.sessionID, repoDir, txPath, at.prompt, now.Add(time.Duration(step)*time.Minute))
			step++
			if dup != tc.emptyWant {
				t.Fatalf("%s %s repeat = %q, want %q", tc.host, at.name, dup, tc.emptyWant)
			}
		}
	}
}
