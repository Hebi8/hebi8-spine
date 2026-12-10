package importer

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

// Entry is the generic neutral JSONL seed import record schema for `h8s import <jsonl_file>`.
type Entry struct {
	Kind string `json:"kind"` // "core" | "rule" | "note" | "trunk" | "handoff" | "mark"

	// Common anchor shorthand (single anchor) or list
	Anchor  string   `json:"anchor,omitempty"`
	Anchors []string `json:"anchors,omitempty"`

	// core fields
	Name            string   `json:"name,omitempty"` // "root.md" | "self.md" | "counterpart.md"
	Content         string   `json:"content,omitempty"`
	EvidenceAnchors []string `json:"evidence_anchors,omitempty"`
	UpdatedAt       int64    `json:"updated_at,omitempty"`

	// rule fields
	SlotKey         string `json:"slot_key,omitempty"`
	Category        string `json:"category,omitempty"`
	ScopeFilter     string `json:"scope_filter,omitempty"`
	Statement       string `json:"statement,omitempty"`
	Premise         string `json:"premise,omitempty"`
	AuthorityAnchor string `json:"authority_anchor,omitempty"`
	DecidedAt       int64  `json:"decided_at,omitempty"`

	// note fields
	ID            string  `json:"id,omitempty"`
	OccurredAt    int64   `json:"occurred_at,omitempty"`
	DayLocal      string  `json:"day_local,omitempty"`
	SealedAt      int64   `json:"sealed_at,omitempty"`
	Scope         string  `json:"scope,omitempty"`
	Domain        string  `json:"domain,omitempty"`
	NoteKind      string  `json:"note_kind,omitempty"`
	StatusTag     string  `json:"status_tag,omitempty"`
	ActorKind     string  `json:"actor_kind,omitempty"`
	NodeID        string  `json:"node_id,omitempty"`
	AuthorModel   string  `json:"author_model,omitempty"`
	Title         string  `json:"title,omitempty"`
	Decision      string  `json:"decision,omitempty"`
	TechWhy       string  `json:"tech_why,omitempty"`
	HumanQuote    string  `json:"human_quote,omitempty"`
	PainSummary   string  `json:"pain_summary,omitempty"`
	FrictionScore float64 `json:"friction_score,omitempty"`
	SupersedesID  string  `json:"supersedes_id,omitempty"`

	// trunk fields
	Level       int      `json:"level,omitempty"`
	TrunkKind   string   `json:"trunk_kind,omitempty"`
	CoversFrom  string   `json:"covers_from,omitempty"`
	CoversTo    string   `json:"covers_to,omitempty"`
	SummaryText string   `json:"summary_text,omitempty"`
	CoveredIDs  []string `json:"covered_ids,omitempty"`
	Pinned      bool     `json:"pinned,omitempty"`
	CreatedAt   int64    `json:"created_at,omitempty"`

	// handoff fields
	WorkKey  string `json:"work_key,omitempty"`
	Actor    string `json:"actor,omitempty"`
	Summary  string `json:"summary,omitempty"`
	NextStep string `json:"next_step,omitempty"`
	Status   string `json:"status,omitempty"`

	// mark fields
	TriggerKey     string  `json:"trigger_key,omitempty"`
	MatchTokens    string  `json:"match_tokens,omitempty"`
	Valence        float64 `json:"valence,omitempty"`
	HitCount       int     `json:"hit_count,omitempty"`
	HalfLifeDays   float64 `json:"half_life_days,omitempty"`
	Lesson         string  `json:"lesson,omitempty"`
	IsSelfFriction bool    `json:"is_self_friction,omitempty"`
	LastHitAt      int64   `json:"last_hit_at,omitempty"`
}

// Summary reports counts imported across kinds plus the exported snapshot rev.
type Summary struct {
	CoreImported    int   `json:"core_imported"`
	RulesImported   int   `json:"rules_imported"`
	NotesImported   int   `json:"notes_imported"`
	TrunkImported   int   `json:"trunk_imported"`
	HandoffImported int   `json:"handoff_imported"`
	MarksImported   int   `json:"marks_imported"`
	NewRev          int64 `json:"new_rev"`
	DryRun          bool  `json:"dry_run"`
}

// ImportFile opens jsonlPath and imports all entries atomically into spine.db, then exports a 10-table snapshot.
func ImportFile(ctx context.Context, paths config.Paths, cfg *config.Config, jsonlPath string, dryRun bool) (Summary, error) {
	f, err := os.Open(jsonlPath)
	if err != nil {
		return Summary{}, fmt.Errorf("open import file %s: %w", jsonlPath, err)
	}
	defer f.Close()
	return ImportReader(ctx, paths, cfg, f, dryRun)
}

// ImportReader validates and imports JSONL seed entries inside a single SQLite transaction under compile.lock.
func ImportReader(ctx context.Context, paths config.Paths, cfg *config.Config, r io.Reader, dryRun bool) (Summary, error) {
	var sum Summary
	sum.DryRun = dryRun

	w, err := store.OpenWriter(ctx, paths)
	if err != nil {
		return sum, err
	}
	defer w.Close()

	nowMs := time.Now().UnixMilli()
	if initialized, err := w.IsInitialized(ctx); err != nil {
		return sum, err
	} else if !initialized {
		if err := w.Init(ctx, cfg, "", nowMs); err != nil {
			return sum, err
		}
	}

	tx, err := w.DB().BeginTx(ctx, nil)
	if err != nil {
		return sum, err
	}
	defer tx.Rollback()

	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	lineNo := 0
	for sc.Scan() {
		lineNo++
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var e Entry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			return sum, fmt.Errorf("line %d: invalid json: %w", lineNo, err)
		}
		if err := applyEntry(ctx, tx, cfg, e, nowMs, &sum); err != nil {
			return sum, fmt.Errorf("line %d (%s): %w", lineNo, e.Kind, err)
		}
	}
	if err := sc.Err(); err != nil {
		return sum, fmt.Errorf("read jsonl: %w", err)
	}

	if dryRun {
		return sum, nil
	}

	rev, err := store.BumpRev(ctx, tx)
	if err != nil {
		return sum, err
	}
	if err := tx.Commit(); err != nil {
		return sum, err
	}
	sum.NewRev = rev

	meta, err := w.ExportSnapshot(ctx)
	if err != nil {
		return sum, fmt.Errorf("export snapshot after import: %w", err)
	}
	sum.NewRev = meta.Rev
	return sum, nil
}

func applyEntry(ctx context.Context, tx *sql.Tx, cfg *config.Config, e Entry, nowMs int64, sum *Summary) error {
	anchors := e.Anchors
	if len(anchors) == 0 && strings.TrimSpace(e.Anchor) != "" {
		anchors = []string{strings.TrimSpace(e.Anchor)}
	}
	domain := strings.TrimSpace(e.Domain)

	switch strings.TrimSpace(e.Kind) {
	case "core":
		evidence := e.EvidenceAnchors
		if len(evidence) == 0 {
			evidence = anchors
		}
		author := e.AuthorModel
		if author == "" {
			author = "import"
		}
		ts := e.UpdatedAt
		if ts <= 0 {
			ts = nowMs
		}
		changed, err := store.UpsertCoreFile(ctx, tx, cfg, e.Name, e.Content, evidence, author, ts)
		if err != nil {
			return err
		}
		if changed {
			sum.CoreImported++
		}
		return nil

	case "rule":
		if domain == "" {
			domain = cfg.DefaultDomain
		}
		auth := strings.TrimSpace(e.AuthorityAnchor)
		if auth == "" && len(anchors) > 0 {
			auth = anchors[0]
		}
		dec := e.DecidedAt
		if dec <= 0 {
			dec = nowMs
		}
		applied, err := store.UpsertSlotRule(ctx, tx, cfg, store.SlotRuleInput{
			SlotKey:         e.SlotKey,
			Domain:          domain,
			Category:        e.Category,
			ScopeFilter:     e.ScopeFilter,
			Statement:       e.Statement,
			Premise:         e.Premise,
			AuthorityAnchor: auth,
			DecidedAt:       dec,
		})
		if err != nil {
			return err
		}
		if applied {
			sum.RulesImported++
		}
		return nil

	case "note":
		scope := strings.TrimSpace(e.Scope)
		if scope == "" {
			scope = "workspace:general"
		}
		if domain == "" {
			d, err := cfg.ResolveDomain(scope, "")
			if err != nil {
				return err
			}
			domain = d
		}
		occ := e.OccurredAt
		if occ <= 0 {
			occ = nowMs
		}
		noteKind := strings.TrimSpace(e.NoteKind)
		if noteKind == "" {
			noteKind = "decision"
		}
		statusTag := strings.TrimSpace(e.StatusTag)
		if statusTag == "" {
			statusTag = "decided"
		}
		actorKind := strings.TrimSpace(e.ActorKind)
		if actorKind == "" {
			actorKind = "legacy"
		}
		auth := strings.TrimSpace(e.AuthorityAnchor)
		if auth == "" && statusTag == "decided" && len(anchors) > 0 {
			auth = anchors[0]
		}
		_, err := store.InsertEventNote(ctx, tx, cfg, store.EventNoteInput{
			ID:              e.ID,
			OccurredAt:      occ,
			DayLocal:        e.DayLocal,
			SealedAt:        e.SealedAt,
			Scope:           scope,
			Domain:          domain,
			Kind:            noteKind,
			StatusTag:       statusTag,
			ActorKind:       actorKind,
			NodeID:          e.NodeID,
			AuthorModel:     e.AuthorModel,
			Title:           e.Title,
			Decision:        e.Decision,
			TechWhy:         e.TechWhy,
			HumanQuote:      e.HumanQuote,
			Premise:         e.Premise,
			PainSummary:     e.PainSummary,
			FrictionScore:   e.FrictionScore,
			Anchors:         anchors,
			AuthorityAnchor: auth,
			SupersedesID:    e.SupersedesID,
		})
		if err != nil {
			return err
		}
		sum.NotesImported++
		return nil

	case "trunk":
		if domain == "" {
			domain = cfg.DefaultDomain
		}
		occ := e.OccurredAt
		if occ <= 0 {
			occ = nowMs
		}
		author := e.AuthorModel
		if author == "" {
			author = "import"
		}
		_, err := store.InsertTrunkNode(ctx, tx, cfg, store.TrunkNodeInput{
			ID:          e.ID,
			Level:       e.Level,
			Kind:        e.TrunkKind,
			Domain:      domain,
			DayLocal:    e.DayLocal,
			OccurredAt:  occ,
			CoversFrom:  e.CoversFrom,
			CoversTo:    e.CoversTo,
			SummaryText: e.SummaryText,
			Anchors:     anchors,
			CoveredIDs:  e.CoveredIDs,
			Pinned:      e.Pinned,
			AuthorModel: author,
			CreatedAt:   e.CreatedAt,
		})
		if err != nil {
			return err
		}
		sum.TrunkImported++
		return nil

	case "handoff":
		scope := strings.TrimSpace(e.Scope)
		if scope == "" {
			scope = "workspace:general"
		}
		if domain == "" {
			d, err := cfg.ResolveDomain(scope, "")
			if err != nil {
				return err
			}
			domain = d
		}
		anchor := strings.TrimSpace(e.Anchor)
		if anchor == "" && len(anchors) > 0 {
			anchor = anchors[0]
		}
		actor := e.Actor
		if actor == "" {
			actor = "human"
		}
		nodeID := e.NodeID
		if nodeID == "" {
			nodeID = cfg.NodeName
			if nodeID == "" {
				nodeID = "local"
			}
		}
		if err := store.UpsertOpenWork(ctx, tx, cfg, store.OpenWorkInput{
			WorkKey:   e.WorkKey,
			Scope:     scope,
			Domain:    domain,
			NodeID:    nodeID,
			Actor:     actor,
			Summary:   e.Summary,
			NextStep:  e.NextStep,
			Anchor:    anchor,
			UpdatedAt: e.UpdatedAt,
			Status:    e.Status,
		}); err != nil {
			return err
		}
		sum.HandoffImported++
		return nil

	case "mark":
		if _, err := store.UpsertMark(ctx, tx, cfg, store.MarkInput{
			TriggerKey:     e.TriggerKey,
			MatchTokens:    e.MatchTokens,
			Valence:        e.Valence,
			HitCount:       e.HitCount,
			HalfLifeDays:   e.HalfLifeDays,
			Lesson:         e.Lesson,
			IsSelfFriction: e.IsSelfFriction,
			LastHitAt:      e.LastHitAt,
			Anchors:        anchors,
		}); err != nil {
			return err
		}
		sum.MarksImported++
		return nil

	default:
		return fmt.Errorf("unsupported import kind %q (expected core|rule|note|trunk|handoff|mark)", e.Kind)
	}
}
