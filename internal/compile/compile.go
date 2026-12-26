package compile

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strconv"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/llm"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

// Options configures a single serialized `h8s compile` execution.
type Options struct {
	Stage0Only        bool
	DryRun            bool
	IgnoreQuietWindow bool
	NowMs             int64         // Optional clock override for deterministic tests
	NowFn             func() int64  // Optional dynamic clock for multi-step watermark/backoff tests
	Reader            source.Reader // Optional override; nil resolves from cfg.Source
	Generator         llm.Generator // Optional override; nil resolves from cfg.LLM for model stages
}

// Result reports full compilation diagnostics for CLI / JSON output.
type Result struct {
	DryRun                 bool     `json:"dry_run"`
	Stage0Only             bool     `json:"stage0_only"`
	Stage0Applied          int      `json:"stage0_applied"`
	Stage0Rejected         int      `json:"stage0_rejected"`
	Stage0Deferred         int      `json:"stage0_deferred"`
	Stage0Rebound          int      `json:"stage0_rebound"`
	Stage0Backbound        int      `json:"stage0_backbound"`
	ForgottenRedacted      int      `json:"forgotten_redacted"`
	EpisodesScanned        int      `json:"episodes_scanned"`
	EpisodesCompiled       int      `json:"episodes_compiled"`
	EpisodesSkipped        int      `json:"episodes_skipped"`
	EpisodesRetry          int      `json:"episodes_retry"`
	EpisodesQuarantine     int      `json:"episodes_quarantined"`
	NotesInserted          int      `json:"notes_inserted"`
	RulesUpdated           int      `json:"rules_updated"`
	MarksUpserted          int      `json:"marks_upserted"`
	TrunkL0Folded          int      `json:"trunk_l0_folded"`
	TrunkL1Folded          int      `json:"trunk_l1_folded"`
	TrunkL2Folded          int      `json:"trunk_l2_folded"`
	Stage2Triggered        bool     `json:"stage2_triggered"`
	Stage2ThreadsUpdated   int      `json:"stage2_threads_updated"`
	Stage2ThreadsOpened    int      `json:"stage2_threads_opened"`
	Stage2CoreEdits        int      `json:"stage2_core_edits"`
	Stage2MarksUpgraded    int      `json:"stage2_marks_upgraded"`
	Stage2ProposalsCreated int      `json:"stage2_proposals_created"`
	Stage2ItemsStripped    int      `json:"stage2_items_stripped"`
	Stage2FailStreak       int      `json:"stage2_fail_streak"`
	Stage2BackoffUntil     int64    `json:"stage2_backoff_until"`
	LLMCalls               int      `json:"llm_calls,omitempty"`
	LLMInputTokens         int      `json:"llm_input_tokens,omitempty"`
	LLMOutputTokens        int      `json:"llm_output_tokens,omitempty"`
	NewRev                 int64    `json:"new_rev"`
	SnapshotExported       bool     `json:"snapshot_exported"`
	Warnings               []string `json:"warnings,omitempty"`
}

func recordLLMUsage(paths config.Paths, nowMs int64, task, fallbackModel string, resp llm.Response, res *Result) {
	model := resp.ModelID
	if model == "" {
		model = fallbackModel
	}
	if res != nil {
		res.LLMCalls++
		res.LLMInputTokens += resp.InputTokens
		res.LLMOutputTokens += resp.OutputTokens
	}
	appendCompileLog(paths, nowMs, "llm_usage", map[string]any{
		"task":          task,
		"model":         model,
		"input_tokens":  resp.InputTokens,
		"output_tokens": resp.OutputTokens,
	})
}

// llmAbort unwinds only the model work. Earlier transactions still need publication.
type llmAbort struct {
	task  string
	cause error
}

func (a *llmAbort) Error() string { return a.task + ": " + a.cause.Error() }

// Run holds compile.lock across ledger application, extraction, iteration and snapshot publication.
func Run(ctx context.Context, paths config.Paths, cfg *config.Config, opts Options) (Result, error) {
	nowFn := opts.NowFn
	if nowFn == nil {
		nowFn = func() int64 {
			if opts.NowMs > 0 {
				return opts.NowMs
			}
			return time.Now().UnixMilli()
		}
	}
	nowMs := opts.NowMs
	if nowMs <= 0 {
		nowMs = nowFn()
	}
	res := Result{
		DryRun:     opts.DryRun,
		Stage0Only: opts.Stage0Only,
	}

	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		return res, err
	}
	defer w.Close()

	initialized, err := w.IsInitialized(ctx)
	if err != nil {
		return res, err
	}
	if !initialized {
		if opts.DryRun {
			return res, fmt.Errorf("spine.db is not initialized (run 'h8s init' first)")
		}
		if err := w.Init(ctx, cfg, "", nowMs); err != nil {
			return res, err
		}
	}

	reader := opts.Reader
	var readerInitErr error
	if reader == nil && (cfg.Source.Driver != "" || cfg.Source.ControlSock != "" || cfg.Source.JSONLDir != "") {
		if r, rerr := source.NewReader(cfg.Source); rerr == nil {
			reader = r
		} else {
			readerInitErr = rerr
		}
	}
	if local, ok := reader.(*source.JSONLReader); ok {
		reader = local.WithWebRoutes(cfg)
	}
	if hr, ok := reader.(*source.H8CReader); ok {
		reader = hr.WithWebRoutes(cfg)
	}

	// Stage 0: 0-LLM deterministic inbox/outbox ledger + late session_bind + MCP 6h back-binding + expiration.
	// Always runs before Stage 1 even when source/LLM initialization fails so CLI records & handoffs commit cleanly.
	s0, err := runStage0(ctx, w, paths, cfg, reader, nowMs, opts.DryRun)
	if err != nil {
		return res, err
	}
	res.Stage0Applied = s0.Applied
	res.Stage0Rejected = s0.Rejected
	res.Stage0Deferred = s0.Deferred
	res.Stage0Rebound = s0.Rebound
	res.Stage0Backbound = s0.Backbound
	stateChanged := s0.StateDirty
	lastStage0FP := captureStage0InputFingerprint(paths)

	// Only an uninterrupted Stage 1 can proceed to collision-driven iteration.
	var stageErr error
	if !opts.Stage0Only {
		stageErr = readerInitErr
		gen := opts.Generator
		if stageErr == nil && gen == nil && cfg.LLM.Driver != "" && !opts.DryRun {
			gen, stageErr = llm.NewGenerator(cfg.LLM, paths)
		}
		if stageErr == nil {
			changed, err := runStage1(ctx, w, paths, cfg, reader, gen, opts, nowMs, &lastStage0FP, &res)
			stateChanged = stateChanged || changed
			var abort *llmAbort
			switch {
			case errors.As(err, &abort):
				event := "llm_transient_abort"
				if abort.task == "fold_trunk" {
					event = "fold_trunk_transient_abort"
				}
				detail, _ := guard.RedactSecrets(abort.Error())
				appendCompileLog(paths, nowMs, event, map[string]any{"error": detail})
				res.Warnings = append(res.Warnings, event+": "+truncateRunes(detail, 180))
			case err != nil:
				stageErr = err
			case cfg.EnableSelfIteration:
				// Stage 1 may have run for a long time. Freeze the watermark before reading evidence.
				stage2NowMs := max(nowMs, nowFn())
				changed, stageErr = runStage2(ctx, w, cfg, gen, stage2NowMs, nowFn, &res)
				stateChanged = stateChanged || changed
			}
		}
	}

	if opts.DryRun {
		revStr, _, _ := w.GetMeta(ctx, "rev")
		res.NewRev, _ = strconv.ParseInt(revStr, 10, 64)
		return res, stageErr
	}

	// Export 10-table snapshot if state changed OR installed snapshot.db lags behind spine.db.
	// Executed even when a later stage encountered an error (e.g., h8c control.sock offline) so
	// Stage 0 explicit records/handoffs are never stranded without a published snapshot.
	spineEpoch, _, err := w.GetMeta(ctx, "epoch")
	if err != nil {
		if stageErr != nil {
			return res, stageErr
		}
		return res, err
	}
	spineRevStr, _, err := w.GetMeta(ctx, "rev")
	if err != nil {
		if stageErr != nil {
			return res, stageErr
		}
		return res, err
	}
	spineRev, _ := strconv.ParseInt(spineRevStr, 10, 64)
	res.NewRev = spineRev

	needExport := stateChanged
	if !needExport {
		installedMeta, verr := store.VerifySnapshotFile(ctx, paths.SnapshotDB())
		if verr != nil || installedMeta.Epoch != spineEpoch || installedMeta.Rev != spineRev {
			needExport = true
		}
	}

	if needExport {
		meta, exportErr := w.ExportSnapshot(ctx)
		if exportErr != nil {
			if stageErr != nil {
				res.Warnings = append(res.Warnings, "export snapshot after compile error: "+exportErr.Error())
				return res, stageErr
			}
			return res, exportErr
		}
		res.NewRev = meta.Rev
		res.SnapshotExported = true
	}

	// Reconcile local outbox.jsonl strictly against the INSTALLED $H8S_CACHE_DIR/snapshot.db.
	if err := pruneLocalOutboxFromInstalledSnapshot(ctx, paths); err != nil {
		res.Warnings = append(res.Warnings, "prune local outbox: "+err.Error())
	}

	return res, stageErr
}

func pruneLocalOutboxFromInstalledSnapshot(ctx context.Context, paths config.Paths) error {
	u := &url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(paths.SnapshotDB()),
		RawQuery: "mode=ro&immutable=1",
	}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	rows, err := db.QueryContext(ctx, `SELECT op_id, kind, status, reason, processed_at FROM processed_ops`)
	if err != nil {
		return err
	}
	processed := make(map[string]outbox.ProcessedEntry)
	for rows.Next() {
		var e outbox.ProcessedEntry
		if err := rows.Scan(&e.OpID, &e.Kind, &e.Status, &e.Reason, &e.ProcessedAt); err != nil {
			rows.Close()
			return err
		}
		processed[e.OpID] = e
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	_, _, err = outbox.Prune(paths.OutboxLock(), paths.OutboxFile(), processed, func(op outbox.Op, entry outbox.ProcessedEntry) {
		appendCompileLog(paths, time.Now().UnixMilli(), "outbox_op_rejected", map[string]any{
			"op_id": op.OpID, "kind": op.Kind, "reason": entry.Reason,
		})
	})
	return err
}
