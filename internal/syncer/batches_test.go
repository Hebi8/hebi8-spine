package syncer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/lock"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

func queueSample(t *testing.T, p config.Paths, id string) {
	t.Helper()
	op := outbox.Op{OpID: id, Origin: outbox.OriginMCP, Kind: outbox.KindNote, Payload: json.RawMessage(`{}`)}
	if err := outbox.Append(p.OutboxLock(), p.OutboxFile(), op, true); err != nil {
		t.Fatal(err)
	}
}

func TestUnlockBoundaryIncludesNewIDsOnce(t *testing.T) {
	p := config.Paths{DataDir: t.TempDir(), CacheDir: t.TempDir()}
	queueSample(t, p, "awaiting-receipt")
	reads := 0
	read := func(path string) ([]outbox.Op, error) {
		reads++
		if reads == 2 {
			// This is the first post-send read. Prove the lock was actually released,
			// then append in the gap before the owner observes the outbox again.
			fl, ok, err := lock.TryAcquireExclusive(p.SyncLock())
			if err != nil || !ok {
				t.Fatalf("recheck ran under sync.lock: %v", err)
			}
			if err := fl.Close(); err != nil {
				t.Fatal(err)
			}
			queueSample(t, p, "at-unlock")
		}
		return outbox.ReadAll(path)
	}
	var sent []string
	res, err := syncBatches(t.Context(), p, "ssh", read, func(ops []outbox.Op) (Result, error) {
		if len(ops) != 1 || len(sent) >= 2 {
			t.Fatalf("unbounded retry or duplicate batch: %v", ops)
		}
		sent = append(sent, ops[0].OpID)
		return Result{AcceptedOps: len(ops), Updated: len(sent) == 1}, nil
	})
	if err != nil || !slices.Equal(sent, []string{"awaiting-receipt", "at-unlock"}) || res.AcceptedOps != 2 || !res.Updated || res.Remaining != 2 {
		t.Fatalf("batches=%v result=%+v err=%v", sent, res, err)
	}
}

func TestRemoteSyncCoalescesWritesDuringEachBatch(t *testing.T) {
	t.Setenv("H8S_SYNC_TOKEN", "")
	for _, transport := range []string{"http", "ssh"} {
		t.Run(transport, func(t *testing.T) {
			p := config.Paths{DataDir: t.TempDir(), CacheDir: t.TempDir()}
			cfg := config.DefaultConfig(config.ProfileCraft)
			cfg.Sync.Transport = transport
			cfg.Sync.SSHTarget = "fake"
			opts := RunOptions{RemoteOnly: true, Quiet: true}
			queueSample(t, p, "first")
			var received [][]string
			handle := func(req SyncRequest) []byte {
				var ids []string
				for _, op := range req.Ops {
					ids = append(ids, op.OpID)
				}
				received = append(received, ids)
				switch len(received) {
				case 1:
					queueSample(t, p, "second")
					queueSample(t, p, "third")
				case 2:
					queueSample(t, p, "fourth")
				case 3:
					return []byte(`{"accepted_ops":1}`)
				default:
					t.Error("retried delivered IDs")
					return []byte("{}")
				}
				// The write-side kick must return without waiting on the active send.
				r, err := RunWithOptions(t.Context(), p, cfg, opts)
				if err != nil || !r.Locked {
					t.Errorf("contending kick: %+v %v", r, err)
				}
				return fmt.Appendf(nil, `{"accepted_ops":%d}`, len(ids))
			}
			if transport == "http" {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var req SyncRequest
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
						t.Error(err)
					}
					_, _ = w.Write(handle(req))
				}))
				defer srv.Close()
				cfg.Sync.URL = srv.URL
				opts.HTTPClient = srv.Client()
			} else {
				opts.SSHRunner = func(_ context.Context, _, _ string, b []byte) ([]byte, error) {
					var req SyncRequest
					if err := json.Unmarshal(b, &req); err != nil {
						return nil, err
					}
					return handle(req), nil
				}
			}
			res, err := RunWithOptions(t.Context(), p, cfg, opts)
			if err != nil || res.AcceptedOps != 4 || res.Remaining != 4 || fmt.Sprint(received) != "[[first] [second third] [fourth]]" {
				t.Fatalf("batches=%v result=%+v err=%v", received, res, err)
			}
		})
	}
}

func TestFollowUpFailureBacksOffWithoutLosingPendingOps(t *testing.T) {
	p := config.Paths{DataDir: t.TempDir(), CacheDir: t.TempDir()}
	cfg := config.DefaultConfig(config.ProfileCraft)
	cfg.Sync.Transport = "ssh"
	cfg.Sync.SSHTarget = "fake"
	calls := 0
	opts := RunOptions{RemoteOnly: true, Quiet: true, NowMs: 1800000000000, SSHRunner: func(ctx context.Context, _, _ string, b []byte) ([]byte, error) {
		calls++
		if calls == 1 {
			queueSample(t, p, "late")
			return []byte("{}"), nil
		}
		return nil, errors.New("offline")
	}}
	res, err := RunWithOptions(t.Context(), p, cfg, opts)
	if err == nil || calls != 2 {
		t.Fatalf("missing error or extra retry: %+v %v", res, err)
	}
	opts.NowMs += 500
	res, err = RunWithOptions(t.Context(), p, cfg, opts)
	if err != nil || !res.BackedOff || calls != 2 {
		t.Fatalf("no backoff: %+v %v", res, err)
	}
	got, err := outbox.ReadAll(p.OutboxFile())
	if err != nil || len(got) != 1 || got[0].OpID != "late" {
		t.Fatal(got, err)
	}
}
func TestLocalInboxCountsNewOpsAndSkipsTerminalReplay(t *testing.T) {
	ctx := t.Context()
	p := config.Paths{ConfigDir: t.TempDir(), DataDir: t.TempDir(), CacheDir: t.TempDir()}
	cfg := config.DefaultConfig(config.ProfileCraft)
	for _, id := range []string{"applied", "rejected"} {
		queueSample(t, p, id)
	}
	for i, want := range []int{2, 0} {
		got, err := RunWithOptions(ctx, p, cfg, RunOptions{NowMs: int64(100 + i)})
		if err != nil || got.AcceptedOps != want || got.Deferred != 2 {
			t.Errorf("sync %d: %+v %v", i, got, err)
		}
	}
	items, err := outbox.ReadInbox(p.InboxDir())
	if err != nil || len(items) != 2 || items[0].ReceivedAt != 100 || items[1].ReceivedAt != 100 {
		t.Fatal(items, err)
	}
	// Snapshot the pending batch as sync does before acquiring compile.lock.
	stale, err := outbox.ReadAll(p.OutboxFile())
	if err != nil {
		t.Fatal(err)
	}
	w, err := store.OpenWriter(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	for _, op := range stale {
		if err = store.RecordProcessedOp(ctx, tx, op.OpID, op.Kind, op.OpID, "", 200); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = store.BumpRev(ctx, tx); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err = w.ExportSnapshot(ctx); err != nil {
		t.Fatal(err)
	}
	for _, op := range stale {
		if err = outbox.RemoveInboxOp(p.InboxDir(), op.OpID); err != nil {
			t.Fatal(err)
		}
	}
	if err = w.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := runLocalSync(ctx, p, cfg, 300, stale)
	if err != nil || got.AcceptedOps != 0 || got.Deferred != 0 || got.Pruned != 2 || got.Remaining != 0 {
		t.Fatal(got, err)
	}
	items, err = outbox.ReadInbox(p.InboxDir())
	if err != nil || len(items) != 0 {
		t.Fatalf("terminal operation re-enqueued: %+v %v", items, err)
	}
}
