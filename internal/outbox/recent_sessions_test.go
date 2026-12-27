package outbox_test

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/outbox"
)

func TestRecentSessionsReadUpsertAndRetentionCap(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	lockPath := filepath.Join(dir, "recent.lock")
	filePath := filepath.Join(dir, "cache", "recent_sessions.json")

	// Empty path and missing file return (nil, nil).
	if got, err := outbox.ReadRecentSessions(""); err != nil || got != nil {
		t.Fatalf("ReadRecentSessions(\"\") = (%v, %v), want (nil, nil)", got, err)
	}
	if got, err := outbox.ReadRecentSessions(filePath); err != nil || got != nil {
		t.Fatalf("ReadRecentSessions(missing) = (%v, %v), want (nil, nil)", got, err)
	}

	// Whitespace-only file returns (nil, nil); corrupt JSON returns an error on Read
	// and is automatically recovered on UpsertRecentSession.
	if err := os.MkdirAll(filepath.Dir(filePath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filePath, []byte("   \n\t "), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := outbox.ReadRecentSessions(filePath); err != nil || got != nil {
		t.Fatalf("ReadRecentSessions(whitespace) = (%v, %v), want (nil, nil)", got, err)
	}
	if err := os.WriteFile(filePath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := outbox.ReadRecentSessions(filePath); err == nil {
		t.Fatal("ReadRecentSessions(corrupt) succeeded, want error")
	}

	// Empty SessionKey is a no-op; valid upsert recovers from corrupt file and normalizes fields.
	if err := outbox.UpsertRecentSession(lockPath, filePath, outbox.RecentSession{NodeID: "n1"}); err != nil {
		t.Fatalf("UpsertRecentSession(empty key): %v", err)
	}
	if err := outbox.UpsertRecentSession(lockPath, filePath, outbox.RecentSession{
		NodeID:        " n1 ",
		SessionKey:    " codex:s1 ",
		Host:          " codex ",
		HostSessionID: " host-1 ",
		InstanceID:    "process:100:1",
		Cwd:           filepath.Join(dir, "a", "..", "repo"),
		Scope:         " repo:acme/app ",
		Domain:        " work ",
		PersonaMode:   " interactive ",
		BoundAt:       1000,
	}); err != nil {
		t.Fatalf("UpsertRecentSession recovery: %v", err)
	}
	entries, err := outbox.ReadRecentSessions(filePath)
	if err != nil || len(entries) != 1 {
		t.Fatalf("ReadRecentSessions = (%+v, %v), want 1 entry", entries, err)
	}
	e := entries[0]
	if e.NodeID != "n1" || e.SessionKey != "codex:s1" || e.HostSessionID != "host-1" ||
		e.Cwd != filepath.Join(dir, "repo") || e.Scope != "repo:acme/app" || e.UpdatedAt != 1000 {
		t.Fatalf("unexpected normalized entry: %+v", e)
	}

	// Keepalive update advances UpdatedAt while preserving earlier BoundAt within the same generation.
	if err := outbox.UpsertRecentSession(lockPath, filePath, outbox.RecentSession{
		NodeID: "n1", SessionKey: "codex:s1", HostSessionID: "host-1", InstanceID: "process:100:1",
		Scope: "repo:acme/app", Domain: "work", PersonaMode: "interactive", BoundAt: 5000, UpdatedAt: 5000,
	}); err != nil {
		t.Fatal(err)
	}
	// Stale older UpdatedAt must not regress the stored entry.
	if err := outbox.UpsertRecentSession(lockPath, filePath, outbox.RecentSession{
		NodeID: "n1", SessionKey: "codex:s1", Scope: "workspace:general", Domain: "life",
		PersonaMode: "interactive", BoundAt: 2000, UpdatedAt: 2000,
	}); err != nil {
		t.Fatal(err)
	}
	entries, err = outbox.ReadRecentSessions(filePath)
	if err != nil || len(entries) != 1 || entries[0].BoundAt != 1000 || entries[0].UpdatedAt != 5000 || entries[0].Scope != "repo:acme/app" {
		t.Fatalf("keepalive/stale guard mismatch: %+v err=%v", entries, err)
	}

	// Same-millisecond close ("off") beats active mode and preserves stripped HostSessionID/InstanceID.
	if err := outbox.UpsertRecentSession(lockPath, filePath, outbox.RecentSession{
		NodeID: "n1", SessionKey: "codex:s1", Scope: "repo:acme/app", Domain: "work",
		PersonaMode: "off", UpdatedAt: 5000,
	}); err != nil {
		t.Fatal(err)
	}
	// Same-millisecond interactive retry cannot overwrite "off".
	if err := outbox.UpsertRecentSession(lockPath, filePath, outbox.RecentSession{
		NodeID: "n1", SessionKey: "codex:s1", Scope: "repo:acme/app", Domain: "work",
		PersonaMode: "interactive", UpdatedAt: 5000,
	}); err != nil {
		t.Fatal(err)
	}
	entries, err = outbox.ReadRecentSessions(filePath)
	if err != nil || len(entries) != 1 || entries[0].PersonaMode != "off" ||
		entries[0].HostSessionID != "host-1" || entries[0].InstanceID != "process:100:1" {
		t.Fatalf("off precedence/preservation failed: %+v err=%v", entries, err)
	}

	// Retention cap keeps strictly the 64 newest entries ordered by UpdatedAt DESC.
	capFile := filepath.Join(dir, "cap_recent.json")
	capLock := filepath.Join(dir, "cap.lock")
	for i := range 70 {
		ts := int64(10_000 + i*10)
		if err := outbox.UpsertRecentSession(capLock, capFile, outbox.RecentSession{
			NodeID: "n1", SessionKey: fmt.Sprintf("codex:k%02d", i),
			Scope: "workspace:general", Domain: "work", PersonaMode: "interactive",
			BoundAt: ts, UpdatedAt: ts,
		}); err != nil {
			t.Fatal(err)
		}
	}
	capped, err := outbox.ReadRecentSessions(capFile)
	if err != nil || len(capped) != 64 {
		t.Fatalf("expected 64 retained entries, got %d err=%v", len(capped), err)
	}
	if capped[0].SessionKey != "codex:k69" || capped[63].SessionKey != "codex:k06" {
		t.Fatalf("unexpected retention ordering: first=%s last=%s", capped[0].SessionKey, capped[63].SessionKey)
	}
}

func TestRecentSessionsGenerationAndResume(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	lockPath := filepath.Join(dir, "recent.lock")
	filePath := filepath.Join(dir, "recent_sessions.json")

	upsert := func(e outbox.RecentSession) {
		t.Helper()
		if err := outbox.UpsertRecentSession(lockPath, filePath, e); err != nil {
			t.Fatalf("UpsertRecentSession(%s): %v", e.SessionKey, err)
		}
	}
	byKey := func() map[string]outbox.RecentSession {
		t.Helper()
		list, err := outbox.ReadRecentSessions(filePath)
		if err != nil {
			t.Fatal(err)
		}
		m := make(map[string]outbox.RecentSession, len(list))
		for _, e := range list {
			m[e.SessionKey] = e
		}
		return m
	}

	// Initial interactive A; worker W on same launcher/host MUST NOT replace A.
	upsert(outbox.RecentSession{
		NodeID: "n1", SessionKey: "codex:A", HostSessionID: "host-1", InstanceID: "inst-1",
		Scope: "repo:acme/a", Domain: "work", PersonaMode: "interactive", BoundAt: 1000, UpdatedAt: 1000,
	})
	upsert(outbox.RecentSession{
		NodeID: "n1", SessionKey: "codex:agent-w1", HostSessionID: "host-1", InstanceID: "inst-1",
		Scope: "repo:acme/a", Domain: "work", PersonaMode: "worker", BoundAt: 1500, UpdatedAt: 1500,
	})
	if m := byKey(); m["codex:A"].ReplacedBy != "" {
		t.Fatalf("worker unexpectedly replaced interactive session: %+v", m["codex:A"])
	}

	// New interactive B on same launcher/host marks A as ReplacedBy="codex:B".
	upsert(outbox.RecentSession{
		NodeID: "n1", SessionKey: "codex:B", HostSessionID: "host-1", InstanceID: "inst-1",
		Scope: "repo:acme/b", Domain: "work", PersonaMode: "interactive", BoundAt: 2000, UpdatedAt: 2000,
	})
	if m := byKey(); m["codex:A"].ReplacedBy != "codex:B" || m["codex:B"].ReplacedBy != "" {
		t.Fatalf("expected A replaced by B: A=%+v B=%+v", m["codex:A"], m["codex:B"])
	}

	// Non-resume re-entry for A preserves ReplacedBy="codex:B".
	upsert(outbox.RecentSession{
		NodeID: "n1", SessionKey: "codex:A", HostSessionID: "host-1", InstanceID: "inst-1",
		Scope: "repo:acme/a", Domain: "work", PersonaMode: "interactive", BoundAt: 3000, UpdatedAt: 3000,
	})
	if m := byKey(); m["codex:A"].ReplacedBy != "codex:B" || m["codex:B"].ReplacedBy != "" {
		t.Fatalf("non-resume re-entry reactivated A: A=%+v B=%+v", m["codex:A"], m["codex:B"])
	}

	// Stale Resume (UpdatedAt <= B.UpdatedAt) must NOT reactivate A.
	upsert(outbox.RecentSession{
		NodeID: "n1", SessionKey: "codex:A", HostSessionID: "host-1", InstanceID: "inst-1",
		Scope: "repo:acme/a", Domain: "work", PersonaMode: "interactive", Resume: true, UpdatedAt: 2000,
	})
	if m := byKey(); m["codex:A"].ReplacedBy != "codex:B" || m["codex:B"].ReplacedBy != "" {
		t.Fatalf("stale resume reactivated A: A=%+v B=%+v", m["codex:A"], m["codex:B"])
	}

	// Strictly newer explicit Resume reactivates A and marks B ReplacedBy="codex:A".
	upsert(outbox.RecentSession{
		NodeID: "n1", SessionKey: "codex:A", HostSessionID: "host-1", InstanceID: "inst-1",
		Scope: "repo:acme/a", Domain: "work", PersonaMode: "interactive", Resume: true, UpdatedAt: 4000,
	})
	if m := byKey(); m["codex:A"].ReplacedBy != "" || m["codex:B"].ReplacedBy != "codex:A" {
		t.Fatalf("explicit resume failed to promote A over B: A=%+v B=%+v", m["codex:A"], m["codex:B"])
	}
}

func TestClaimRecentSessionValidationAndConcurrency(t *testing.T) {
	t.Parallel()

	base := outbox.RecentSession{
		Generation:      1,
		NodeID:          "n1",
		SessionKey:      "claude-code:dead-1",
		Host:            "claude",
		HostSessionID:   "host-1",
		InstanceID:      "process:999999:111",
		NativeConfirmed: true,
		Scope:           "repo:acme/app",
		Domain:          "work",
		PersonaMode:     "interactive",
		BoundAt:         1000,
		UpdatedAt:       2000,
	}

	rejectCases := []struct {
		name  string
		seed  []outbox.RecentSession
		exp   outbox.RecentSession
		next  outbox.RecentSession
		dirty string // optional corrupt JSON override
	}{
		{
			name: "empty_expected_key",
			seed: []outbox.RecentSession{base},
			exp:  outbox.RecentSession{NodeID: "n1"},
			next: outbox.RecentSession{NodeID: "n1", InstanceID: "process:2:2"},
		},
		{
			name: "mismatched_next_key",
			seed: []outbox.RecentSession{base},
			exp:  base,
			next: outbox.RecentSession{NodeID: "n1", SessionKey: "claude-code:other", InstanceID: "process:2:2"},
		},
		{
			name: "empty_next_instance",
			seed: []outbox.RecentSession{base},
			exp:  base,
			next: outbox.RecentSession{NodeID: "n1", SessionKey: base.SessionKey},
		},
		{
			name: "missing_entry",
			seed: nil,
			exp:  base,
			next: withInstance(base, "process:2:2"),
		},
		{
			name: "instance_mismatch",
			seed: []outbox.RecentSession{withInstance(base, "process:other:9")},
			exp:  base,
			next: withInstance(base, "process:2:2"),
		},
		{
			name: "off_entry_rejected",
			seed: []outbox.RecentSession{mutateSession(base, func(s *outbox.RecentSession) { s.PersonaMode = "off" })},
			exp:  mutateSession(base, func(s *outbox.RecentSession) { s.PersonaMode = "off" }),
			next: mutateSession(withInstance(base, "process:2:2"), func(s *outbox.RecentSession) { s.PersonaMode = "off" }),
		},
		{
			name: "replaced_entry_rejected",
			seed: []outbox.RecentSession{mutateSession(base, func(s *outbox.RecentSession) { s.ReplacedBy = "claude-code:newer" })},
			exp:  base,
			next: withInstance(base, "process:2:2"),
		},
		{
			name: "unconfirmed_native_rejected",
			seed: []outbox.RecentSession{mutateSession(base, func(s *outbox.RecentSession) { s.NativeConfirmed = false })},
			exp:  base,
			next: withInstance(base, "process:2:2"),
		},
		{
			name: "ambient_leak_blocks_claim",
			seed: []outbox.RecentSession{
				base,
				{
					NodeID: "n1", SessionKey: "claude-code:other", InstanceID: "process:3:3",
					AmbientNativeKey: base.SessionKey, PersonaMode: "interactive", UpdatedAt: 2500,
				},
			},
			exp:  base,
			next: withInstance(base, "process:2:2"),
		},
		{
			name: "active_binding_on_next_instance_blocks_claim",
			seed: []outbox.RecentSession{
				base,
				{
					NodeID: "n1", SessionKey: "claude-code:already-bound", InstanceID: "process:2:2",
					Scope: "repo:acme/other", Domain: "work", PersonaMode: "interactive", UpdatedAt: 2500,
				},
			},
			exp:  base,
			next: withInstance(base, "process:2:2"),
		},
		{
			name:  "corrupt_file_refuses_claim",
			dirty: "{corrupt",
			exp:   base,
			next:  withInstance(base, "process:2:2"),
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			lockPath := filepath.Join(dir, "recent.lock")
			filePath := filepath.Join(dir, "recent.json")
			if tc.dirty != "" {
				if err := os.WriteFile(filePath, []byte(tc.dirty), 0o600); err != nil {
					t.Fatal(err)
				}
			} else {
				for _, s := range tc.seed {
					if err := outbox.UpsertRecentSession(lockPath, filePath, s); err != nil {
						t.Fatal(err)
					}
				}
			}
			ok, err := outbox.ClaimRecentSession(lockPath, filePath, tc.exp, tc.next)
			if err != nil || ok {
				t.Fatalf("ClaimRecentSession = (%v, %v), want (false, nil)", ok, err)
			}
		})
	}

	t.Run("atomic_cas_and_concurrent_racers", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		lockPath := filepath.Join(dir, "recent.lock")
		filePath := filepath.Join(dir, "recent.json")
		if err := outbox.UpsertRecentSession(lockPath, filePath, base); err != nil {
			t.Fatal(err)
		}

		const racers = 16
		start := make(chan struct{})
		var wins atomic.Int32
		var winnerID sync.Map
		var wg sync.WaitGroup
		for i := range racers {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				cand := withInstance(base, fmt.Sprintf("process:777%02d:%d", idx, idx+1))
				cand.BoundAt = 9000 // Must preserve original earlier BoundAt=1000.
				cand.UpdatedAt = int64(3000 + idx)
				<-start
				ok, err := outbox.ClaimRecentSession(lockPath, filePath, base, cand)
				if err != nil {
					t.Errorf("racer %d ClaimRecentSession error: %v", idx, err)
					return
				}
				if ok {
					wins.Add(1)
					winnerID.Store("winner", cand)
				}
			}(i)
		}
		close(start)
		wg.Wait()

		if wins.Load() != 1 {
			t.Fatalf("expected strictly 1 CAS winner among %d racers, got %d", racers, wins.Load())
		}
		rawWinner, _ := winnerID.Load("winner")
		want := rawWinner.(outbox.RecentSession)

		// Second claim with stale expected must fail.
		if ok, err := outbox.ClaimRecentSession(lockPath, filePath, base, withInstance(base, "process:888:8")); err != nil || ok {
			t.Fatalf("stale re-claim = (%v, %v), want (false, nil)", ok, err)
		}
		got, err := outbox.ReadRecentSessions(filePath)
		if err != nil || len(got) != 1 {
			t.Fatalf("ReadRecentSessions = (%+v, %v), want 1 entry", got, err)
		}
		if got[0].InstanceID != want.InstanceID || got[0].BoundAt != 1000 || got[0].UpdatedAt != want.UpdatedAt {
			t.Fatalf("unexpected claimed entry: got %+v, want InstanceID=%q BoundAt=1000 UpdatedAt=%d",
				got[0], want.InstanceID, want.UpdatedAt)
		}
	})
}

func withInstance(s outbox.RecentSession, instanceID string) outbox.RecentSession {
	s.InstanceID = instanceID
	return s
}

func mutateSession(s outbox.RecentSession, fn func(*outbox.RecentSession)) outbox.RecentSession {
	fn(&s)
	return s
}

func TestRecentSessionsEpochShownPreservationAndUpdate(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "recent.lock")
	filePath := filepath.Join(dir, "recent_sessions.json")

	// Initial epoch-start render records EpochShownIDs (with dedup and trim).
	if err := outbox.UpsertRecentSession(lockPath, filePath, outbox.RecentSession{
		Generation:      1,
		ResetEpochShown: true,
		NodeID:          "n1",
		SessionKey:      "antigravity:s1",
		Host:            "antigravity",
		InstanceID:      "inst-1",
		NativeConfirmed: true,
		Scope:           "repo:acme/app",
		Domain:          "work",
		PersonaMode:     "interactive",
		EpochShownIDs:   []string{" n_1 ", "mark:mech:lock", "n_1", ""},
		BoundAt:         1000,
		UpdatedAt:       1000,
	}); err != nil {
		t.Fatal(err)
	}

	// Same-generation update without EpochShownIDs/ResetEpochShown preserves EpochShownIDs.
	if err := outbox.UpsertRecentSession(lockPath, filePath, outbox.RecentSession{
		Generation:  1,
		NodeID:      "n1",
		SessionKey:  "antigravity:s1",
		Scope:       "repo:acme/app",
		Domain:      "work",
		PersonaMode: "interactive",
		UpdatedAt:   2000,
	}); err != nil {
		t.Fatal(err)
	}
	entries, err := outbox.ReadRecentSessions(filePath)
	if err != nil || len(entries) != 1 || len(entries[0].EpochShownIDs) != 2 || entries[0].EpochShownIDs[0] != "n_1" || entries[0].EpochShownIDs[1] != "mark:mech:lock" {
		t.Fatalf("expected preserved EpochShownIDs, got %+v err=%v", entries, err)
	}

	// Mid-epoch append merges >256 IDs without truncating newer additions.
	many := make([]string, 0, 270)
	for i := range 270 {
		many = append(many, fmt.Sprintf("n_many_%03d", i))
	}
	if err := outbox.UpdateRecentSessionEpochShown(lockPath, filePath, "n1", "antigravity:s1", many, false, 3000, outbox.RecentSession{}); err != nil {
		t.Fatal(err)
	}
	if err := outbox.UpdateRecentSessionEpochShown(lockPath, filePath, "n1", "antigravity:s1", []string{"n_tail_after_270", "n_many_000"}, false, 3500, outbox.RecentSession{}); err != nil {
		t.Fatal(err)
	}
	entries, _ = outbox.ReadRecentSessions(filePath)
	if len(entries[0].EpochShownIDs) != 273 || entries[0].EpochShownIDs[272] != "n_tail_after_270" || entries[0].BoundAt != 1000 || entries[0].UpdatedAt != 3500 {
		t.Fatalf("expected >256 appended EpochShownIDs without truncation, got len=%d last=%q", len(entries[0].EpochShownIDs), entries[0].EpochShownIDs[len(entries[0].EpochShownIDs)-1])
	}

	// Checkpoint epoch reset replaces EpochShownIDs cleanly.
	if err := outbox.UpdateRecentSessionEpochShown(lockPath, filePath, "n1", "antigravity:s1", []string{"n_fresh"}, true, 4000, outbox.RecentSession{}); err != nil {
		t.Fatal(err)
	}
	entries, _ = outbox.ReadRecentSessions(filePath)
	if len(entries[0].EpochShownIDs) != 1 || entries[0].EpochShownIDs[0] != "n_fresh" {
		t.Fatalf("expected replaced EpochShownIDs, got %+v", entries[0])
	}

	// Explicit ResetEpochShown with nil slice clears EpochShownIDs.
	if err := outbox.UpsertRecentSession(lockPath, filePath, outbox.RecentSession{
		Generation:      1,
		ResetEpochShown: true,
		NodeID:          "n1",
		SessionKey:      "antigravity:s1",
		Scope:           "repo:acme/app",
		Domain:          "work",
		PersonaMode:     "interactive",
		UpdatedAt:       5000,
	}); err != nil {
		t.Fatal(err)
	}
	entries, _ = outbox.ReadRecentSessions(filePath)
	if len(entries[0].EpochShownIDs) != 0 {
		t.Fatalf("expected cleared EpochShownIDs on explicit reset, got %+v", entries[0].EpochShownIDs)
	}
}
