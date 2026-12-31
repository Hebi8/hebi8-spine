package outbox_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/outbox"
)

func TestOutboxHelpersAndIDs(t *testing.T) {
	t.Parallel()

	t.Run("call_id_hash", func(t *testing.T) {
		t.Parallel()
		for _, short := range []string{"", "1", "req-12345678901"} {
			if got := outbox.CallIDHash(short); got != "" {
				t.Errorf("CallIDHash(%q) = %q, want empty", short, got)
			}
		}
		h1 := outbox.CallIDHash("call_0123456789abcdef")
		h2 := outbox.CallIDHash("call_0123456789abcdef")
		h3 := outbox.CallIDHash("call_fedcba9876543210")
		if len(h1) != 64 || h1 != h2 || h1 == h3 {
			t.Fatalf("unexpected CallIDHash values: h1=%q h2=%q h3=%q", h1, h2, h3)
		}
	})

	t.Run("binding_and_closing_ids", func(t *testing.T) {
		t.Parallel()
		det := outbox.DeterministicBindOpID("node-1", "codex:sess-1", "interactive")
		if !strings.HasPrefix(det, "bind_") || len(det) != len("bind_")+24 {
			t.Fatalf("unexpected DeterministicBindOpID format: %q", det)
		}
		if gen0 := outbox.BindingID("node-1", "codex:sess-1", "interactive", 0); gen0 != det {
			t.Fatalf("gen0 BindingID %q != DeterministicBindOpID %q", gen0, det)
		}
		gen1 := outbox.BindingID("node-1", "codex:sess-1", "interactive", 1)
		gen2 := outbox.BindingID("node-1", "codex:sess-1", "interactive", 2)
		if gen1 == det || gen2 == gen1 {
			t.Fatalf("expected distinct generation BindingIDs: gen0=%q gen1=%q gen2=%q", det, gen1, gen2)
		}
		op := outbox.Op{
			NodeID:     "node-1",
			SessionKey: "codex:sess-1",
			Caller:     &outbox.Caller{Generation: 2, Scope: "repo:acme/app", Domain: "work"},
		}
		wantClose := outbox.BindingID("node-1", "codex:sess-1", "off", 2)
		if got := op.ClosingID(); got != wantClose {
			t.Fatalf("ClosingID() = %q, want %q", got, wantClose)
		}
	})

	t.Run("bound_caller_and_op_id", func(t *testing.T) {
		t.Parallel()
		cases := []struct {
			name string
			op   outbox.Op
			want bool
		}{
			{"nil_caller", outbox.Op{SessionKey: "codex:a"}, false},
			{"empty_key", outbox.Op{Caller: &outbox.Caller{Scope: "repo:a/b", Domain: "work"}}, false},
			{"placeholder_key", outbox.Op{SessionKey: "mcp:default", Caller: &outbox.Caller{Scope: "repo:a/b", Domain: "work"}}, false},
			{"missing_scope", outbox.Op{SessionKey: "codex:a", Caller: &outbox.Caller{Domain: "work"}}, false},
			{"missing_domain", outbox.Op{SessionKey: "codex:a", Caller: &outbox.Caller{Scope: "repo:a/b"}}, false},
			{"bound", outbox.Op{SessionKey: "codex:a", Caller: &outbox.Caller{Scope: "repo:a/b", Domain: "work"}}, true},
		}
		for _, tc := range cases {
			if got := tc.op.BoundCaller(); got != tc.want {
				t.Errorf("%s: BoundCaller() = %v, want %v", tc.name, got, tc.want)
			}
		}

		defID := outbox.NewOpID("")
		if !strings.HasPrefix(defID, "op_") || len(defID) != len("op_")+24 {
			t.Fatalf("unexpected default NewOpID: %q", defID)
		}
		rec1 := outbox.NewOpID("rec")
		rec2 := outbox.NewOpID("rec")
		if !strings.HasPrefix(rec1, "rec_") || rec1 == rec2 {
			t.Fatalf("unexpected prefixed NewOpIDs: %q %q", rec1, rec2)
		}
		raw, err := outbox.MarshalPayload(outbox.HandoffPayload{WorkKey: "wk:1", Summary: "done"})
		if err != nil || !strings.Contains(string(raw), `"work_key":"wk:1"`) {
			t.Fatalf("MarshalPayload failed: raw=%s err=%v", raw, err)
		}
	})
}

func TestOutboxAppendReadAndPrune(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	lockPath := filepath.Join(dir, "outbox.lock")
	outboxPath := filepath.Join(dir, "nested", "outbox.jsonl")

	// Missing file returns (nil, nil).
	ops, err := outbox.ReadAll(outboxPath)
	if err != nil || ops != nil {
		t.Fatalf("ReadAll missing file = (%v, %v), want (nil, nil)", ops, err)
	}

	// Validation rejects missing op_id or kind.
	if err := outbox.Append(lockPath, outboxPath, outbox.Op{Kind: outbox.KindNote}, false); err == nil {
		t.Fatal("Append allowed empty op_id")
	}
	if err := outbox.Append(lockPath, outboxPath, outbox.Op{OpID: "op_missing_kind"}, false); err == nil {
		t.Fatal("Append allowed empty kind")
	}

	// Append ops with both doFsync=false and doFsync=true.
	payload, err := outbox.MarshalPayload(outbox.HandoffPayload{WorkKey: "wk:1", Summary: "step"})
	if err != nil {
		t.Fatal(err)
	}
	seedOps := []outbox.Op{
		{OpID: "op_1", Kind: outbox.KindSessionBind, Origin: outbox.OriginHook, NodeID: "n1", CreatedAt: 100, Payload: payload},
		{OpID: "op_2", Kind: outbox.KindNote, Origin: outbox.OriginMCP, NodeID: "n1", CreatedAt: 200, Payload: payload},
		{OpID: "op_3", Kind: outbox.KindHandoff, Origin: outbox.OriginCLI, NodeID: "n1", CreatedAt: 300, Payload: payload},
	}
	for i, op := range seedOps {
		if err := outbox.Append(lockPath, outboxPath, op, i > 0); err != nil {
			t.Fatalf("Append %s: %v", op.OpID, err)
		}
	}

	// Inject blank and corrupt lines to verify ReadAll tolerates them safely.
	f, err := os.OpenFile(outboxPath, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("\n{not-json}\n{\"v\":1,\"kind\":\"note\"}\n"); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	ops, err = outbox.ReadAll(outboxPath)
	if err != nil || len(ops) != 3 {
		t.Fatalf("ReadAll = (%d ops, %v), want 3 valid ops", len(ops), err)
	}
	if ops[0].V != outbox.EnvelopeVersion || ops[0].OpID != "op_1" || ops[2].OpID != "op_3" {
		t.Fatalf("unexpected ops order/version: %+v", ops)
	}

	// Prune with empty processed map is a no-op.
	removed, rem, err := outbox.Prune(lockPath, outboxPath, nil, nil)
	if err != nil || removed != 0 || rem != 3 {
		t.Fatalf("Prune(nil) = (%d, %d, %v), want (0, 3, nil)", removed, rem, err)
	}

	// Prune applied + rejected ops, verifying onRejected fires only for rejected entries.
	processed := map[string]outbox.ProcessedEntry{
		"op_1": {OpID: "op_1", Kind: outbox.KindSessionBind, Status: "applied", ProcessedAt: 400},
		"op_2": {OpID: "op_2", Kind: outbox.KindNote, Status: "rejected", Reason: "unverified", ProcessedAt: 401},
	}
	var rejected []string
	removed, rem, err = outbox.Prune(lockPath, outboxPath, processed, func(op outbox.Op, entry outbox.ProcessedEntry) {
		rejected = append(rejected, op.OpID+":"+entry.Reason)
	})
	if err != nil || removed != 2 || rem != 1 {
		t.Fatalf("Prune = (%d, %d, %v), want (2, 1, nil)", removed, rem, err)
	}
	if len(rejected) != 1 || rejected[0] != "op_2:unverified" {
		t.Fatalf("unexpected rejected callbacks: %v", rejected)
	}

	// Second Prune with the same processed map is idempotent.
	removed, rem, err = outbox.Prune(lockPath, outboxPath, processed, nil)
	if err != nil || removed != 0 || rem != 1 {
		t.Fatalf("idempotent Prune = (%d, %d, %v), want (0, 1, nil)", removed, rem, err)
	}

	// Appending after atomic rename writes to the live file, not the replaced inode.
	if err := outbox.Append(lockPath, outboxPath, outbox.Op{
		OpID: "op_4", Kind: outbox.KindRule, Origin: outbox.OriginCLI, NodeID: "n1", CreatedAt: 500, Payload: payload,
	}, true); err != nil {
		t.Fatalf("Append post-prune: %v", err)
	}
	ops, err = outbox.ReadAll(outboxPath)
	if err != nil || len(ops) != 2 || ops[0].OpID != "op_3" || ops[1].OpID != "op_4" {
		t.Fatalf("post-prune ReadAll = (%+v, %v), want [op_3, op_4]", ops, err)
	}
}

func TestOutboxConcurrentAppendAndPrune(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	lockPath := filepath.Join(dir, "outbox.lock")
	outboxPath := filepath.Join(dir, "outbox.jsonl")
	payload := json.RawMessage(`{"work_key":"wk:race"}`)

	const (
		prunedCount = 20
		keptWriters = 4
		opsPerWrite = 10
	)
	processed := make(map[string]outbox.ProcessedEntry, prunedCount)
	for i := range prunedCount {
		id := fmt.Sprintf("done_%02d", i)
		processed[id] = outbox.ProcessedEntry{OpID: id, Kind: outbox.KindHandoff, Status: "applied", ProcessedAt: 1000}
		if err := outbox.Append(lockPath, outboxPath, outbox.Op{
			OpID: id, Kind: outbox.KindHandoff, Origin: outbox.OriginMCP, CreatedAt: int64(i), Payload: payload,
		}, false); err != nil {
			t.Fatal(err)
		}
	}

	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, keptWriters*opsPerWrite+4)

	for w := range keptWriters {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			for j := range opsPerWrite {
				op := outbox.Op{
					OpID:      fmt.Sprintf("keep_%d_%02d", worker, j),
					Kind:      outbox.KindHandoff,
					Origin:    outbox.OriginMCP,
					CreatedAt: int64(100 + worker*100 + j),
					Payload:   payload,
				}
				if err := outbox.Append(lockPath, outboxPath, op, false); err != nil {
					errCh <- err
					return
				}
			}
		}(w)
	}
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, _, err := outbox.Prune(lockPath, outboxPath, processed, nil); err != nil {
				errCh <- err
			}
		}()
	}

	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent outbox error: %v", err)
	}

	// Final prune cleans up if any prune ran before all appends settled; all kept ops must survive.
	if _, _, err := outbox.Prune(lockPath, outboxPath, processed, nil); err != nil {
		t.Fatal(err)
	}
	ops, err := outbox.ReadAll(outboxPath)
	if err != nil {
		t.Fatal(err)
	}
	wantTotal := keptWriters * opsPerWrite
	if len(ops) != wantTotal {
		t.Fatalf("expected %d kept ops after concurrent append/prune, got %d", wantTotal, len(ops))
	}
	seen := make(map[string]bool, len(ops))
	for _, op := range ops {
		if !strings.HasPrefix(op.OpID, "keep_") || seen[op.OpID] {
			t.Fatalf("unexpected or duplicate op after race: %+v", op)
		}
		seen[op.OpID] = true
	}
}

func TestInboxWriteReadRemoveAndValidation(t *testing.T) {
	t.Parallel()

	inboxDir := filepath.Join(t.TempDir(), "inbox")

	// Nonexistent inbox dir returns (nil, nil).
	items, err := outbox.ReadInbox(inboxDir)
	if err != nil || items != nil {
		t.Fatalf("ReadInbox missing dir = (%v, %v), want (nil, nil)", items, err)
	}

	// OpID validation rejects traversal, separators, whitespace, and control chars.
	for _, bad := range []string{"", "a/b", `a\b`, "../escape", "op..1", " lead", "trail ", "bad\x01id", "bad\x7fid"} {
		if err := outbox.ValidateOpID(bad); err == nil {
			t.Errorf("ValidateOpID(%q) succeeded, want error", bad)
		}
		if _, err := outbox.InboxPath(inboxDir, bad); err == nil {
			t.Errorf("InboxPath(%q) succeeded, want error", bad)
		}
		if err := outbox.RemoveInboxOp(inboxDir, bad); err == nil {
			t.Errorf("RemoveInboxOp(%q) succeeded, want error", bad)
		}
	}

	payload := json.RawMessage(`{"work_key":"wk:inbox"}`)
	if _, err := outbox.WriteInboxOp(inboxDir, outbox.Op{OpID: "op_nokind", Payload: payload}, 1000); err == nil {
		t.Fatal("WriteInboxOp allowed empty kind")
	}

	// Write out-of-order CreatedAt ops plus equal CreatedAt tie-break by OpID.
	inputs := []struct {
		op         outbox.Op
		receivedAt int64
	}{
		{outbox.Op{OpID: "op_b", Kind: outbox.KindNote, CreatedAt: 200, Payload: payload}, 5000},
		{outbox.Op{OpID: "op_a", Kind: outbox.KindNote, CreatedAt: 200, Payload: payload}, 5001},
		{outbox.Op{OpID: "op_early", Kind: outbox.KindRule, CreatedAt: 100, Payload: payload}, 5002},
	}
	for _, in := range inputs {
		written, err := outbox.WriteInboxOp(inboxDir, in.op, in.receivedAt)
		if err != nil || !written {
			t.Fatalf("WriteInboxOp(%s) = (%v, %v), want (true, nil)", in.op.OpID, written, err)
		}
	}

	// Duplicate write returns written=false and preserves first ReceivedAt.
	written, err := outbox.WriteInboxOp(inboxDir, inputs[0].op, 9999)
	if err != nil || written {
		t.Fatalf("duplicate WriteInboxOp = (%v, %v), want (false, nil)", written, err)
	}

	// Seed noise entries that ReadInbox must ignore.
	if err := os.MkdirAll(filepath.Join(inboxDir, "subdir"), 0o700); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		".inbox-temp.json": `{"received_at":1,"op":{"op_id":"ignored_dot","kind":"note"}}`,
		"readme.txt":       `not json`,
		"corrupt.json":     `{broken`,
		"empty_id.json":    `{"received_at":1,"op":{"kind":"note"}}`,
	} {
		if err := os.WriteFile(filepath.Join(inboxDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	items, err = outbox.ReadInbox(inboxDir)
	if err != nil || len(items) != 3 {
		t.Fatalf("ReadInbox = (%d items, %v), want 3", len(items), err)
	}
	wantIDs := []string{"op_early", "op_a", "op_b"}
	for i, wantID := range wantIDs {
		if items[i].Op.OpID != wantID || items[i].Op.V != outbox.EnvelopeVersion {
			t.Fatalf("item[%d] = %+v, want op_id=%s v=%d", i, items[i], wantID, outbox.EnvelopeVersion)
		}
	}
	if items[2].ReceivedAt != 5000 {
		t.Fatalf("duplicate write overwrote original ReceivedAt: got %d, want 5000", items[2].ReceivedAt)
	}

	// RemoveInboxOp deletes once and stays idempotent on second call.
	if err := outbox.RemoveInboxOp(inboxDir, "op_a"); err != nil {
		t.Fatalf("RemoveInboxOp: %v", err)
	}
	if err := outbox.RemoveInboxOp(inboxDir, "op_a"); err != nil {
		t.Fatalf("idempotent RemoveInboxOp: %v", err)
	}
	items, err = outbox.ReadInbox(inboxDir)
	if err != nil || len(items) != 2 {
		t.Fatalf("post-remove ReadInbox = (%d items, %v), want 2", len(items), err)
	}

	// Concurrent WriteInboxOp for the same OpID lets strictly one writer win via os.Link.
	const racers = 12
	start := make(chan struct{})
	var wins atomic.Int32
	var wg sync.WaitGroup
	raceOp := outbox.Op{OpID: "op_race_dedup", Kind: outbox.KindHandoff, CreatedAt: 300, Payload: payload}
	for i := range racers {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			<-start
			ok, werr := outbox.WriteInboxOp(inboxDir, raceOp, int64(7000+n))
			if werr != nil {
				t.Errorf("concurrent WriteInboxOp(%d): %v", n, werr)
				return
			}
			if ok {
				wins.Add(1)
			}
		}(i)
	}
	close(start)
	wg.Wait()
	if wins.Load() != 1 {
		t.Fatalf("expected strictly 1 concurrent WriteInboxOp winner, got %d", wins.Load())
	}
}

func TestPruneQuarantinesCorruptLines(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "outbox.lock")
	outboxPath := filepath.Join(dir, "outbox.jsonl")
	corruptPath := filepath.Join(dir, "outbox.corrupt.jsonl")

	validDone, err := json.Marshal(outbox.Op{V: 1, OpID: "op_done", Kind: outbox.KindHandoff, Origin: outbox.OriginCLI, NodeID: "n1", SessionKey: "s1", CreatedAt: 1, Payload: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	validKeep, err := json.Marshal(outbox.Op{V: 1, OpID: "op_keep", Kind: outbox.KindHandoff, Origin: outbox.OriginCLI, NodeID: "n1", SessionKey: "s1", CreatedAt: 2, Payload: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	corruptLine := `{"v":1,"op_id":"op_half_written"`
	raw := string(validDone) + "\n" + corruptLine + "\n" + string(validKeep) + "\n"
	if err := os.WriteFile(outboxPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	processed := map[string]outbox.ProcessedEntry{
		"op_done": {OpID: "op_done", Kind: outbox.KindHandoff, Status: "applied", ProcessedAt: 10},
	}
	removed, remaining, err := outbox.Prune(lockPath, outboxPath, processed, nil)
	if err != nil {
		t.Fatalf("Prune failed: %v", err)
	}
	if removed != 1 || remaining != 1 {
		t.Fatalf("Prune = (removed=%d, remaining=%d), want (1, 1)", removed, remaining)
	}

	ops, err := outbox.ReadAll(outboxPath)
	if err != nil || len(ops) != 1 || ops[0].OpID != "op_keep" {
		t.Fatalf("unexpected remaining ops: %+v err=%v", ops, err)
	}
	info, err := os.Stat(corruptPath)
	if err != nil {
		t.Fatalf("expected quarantine file: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("quarantine file mode = %o, want 0600", info.Mode().Perm())
	}
	data, err := os.ReadFile(corruptPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != corruptLine+"\n" {
		t.Fatalf("quarantine content = %q, want %q", string(data), corruptLine+"\n")
	}

	t.Run("append_after_torn_tail_without_newline", func(t *testing.T) {
		t.Parallel()
		subDir := t.TempDir()
		lp := filepath.Join(subDir, "outbox.lock")
		opPath := filepath.Join(subDir, "outbox.jsonl")
		cp := filepath.Join(subDir, "outbox.corrupt.jsonl")

		torn := `{"v":1,"op_id":"op_torn"`
		if err := os.WriteFile(opPath, []byte(torn), 0o600); err != nil {
			t.Fatal(err)
		}
		good := outbox.Op{V: 1, OpID: "op_after_torn", Kind: outbox.KindHandoff, Origin: outbox.OriginCLI, NodeID: "n1", SessionKey: "s1", CreatedAt: 3, Payload: json.RawMessage(`{}`)}
		if err := outbox.Append(lp, opPath, good, false); err != nil {
			t.Fatalf("Append after torn tail: %v", err)
		}
		if _, remaining, err := outbox.Prune(lp, opPath, nil, nil); err != nil || remaining != 1 {
			t.Fatalf("Prune after torn tail = (remaining=%d, err=%v), want (1, nil)", remaining, err)
		}
		gotOps, err := outbox.ReadAll(opPath)
		if err != nil || len(gotOps) != 1 || gotOps[0].OpID != "op_after_torn" {
			t.Fatalf("expected op_after_torn to survive, got %+v err=%v", gotOps, err)
		}
		qData, err := os.ReadFile(cp)
		if err != nil || string(qData) != torn+"\n" {
			t.Fatalf("quarantine = (%q, %v), want %q", string(qData), err, torn+"\n")
		}
	})
}
