package spine

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"strings"

	sdk "github.com/Hebi8/hebi8-spine/pkg/spine"
)

type View struct {
	Settings
	HasSnapshot      bool                    `json:"has_snapshot"`
	SnapshotRev      int64                   `json:"snapshot_rev"`
	PendingOutbox    int                     `json:"pending_outbox"`
	PendingRecords   map[string]int          `json:"pending_records"`
	PendingProposals map[string]string       `json:"pending_proposals"`
	PendingCore      map[string]bool         `json:"pending_core"`
	Core             map[string]sdk.CoreFile `json:"core"`
	SlotRules        []sdk.SlotRule          `json:"slot_rules"`
	EventNotes       []sdk.EventNote         `json:"event_notes"`
	OpenWorks        []sdk.OpenWork          `json:"open_works"`
	Marks            []sdk.Mark              `json:"marks"`
	Threads          []sdk.Thread            `json:"threads"`
	TrunkNodes       []sdk.TrunkNode         `json:"trunk_nodes"`
	Proposals        []sdk.Proposal          `json:"proposals"`
}

type outboxOp struct {
	ID      string          `json:"op_id"`
	Kind    string          `json:"kind"`
	Origin  string          `json:"origin"`
	Created int64           `json:"created_at"`
	Payload json.RawMessage `json:"payload"`
}

func (b *Bridge) readOutbox() ([]outboxOp, error) {
	f, err := os.Open(b.paths.H8SOutboxFile())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 64*1024)
	var ops []outboxOp
	seen := map[string]bool{}
	for {
		line, rerr := br.ReadBytes('\n')
		if len(line) > 0 {
			if errors.Is(rerr, io.EOF) && line[len(line)-1] != '\n' {
				return ops, nil
			}
			trimmed := strings.TrimSpace(string(line))
			if trimmed != "" {
				var op outboxOp
				if json.Unmarshal([]byte(trimmed), &op) == nil && op.ID != "" && !seen[op.ID] {
					seen[op.ID] = true
					ops = append(ops, op)
				}
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				return ops, nil
			}
			return nil, rerr
		}
	}
}

// LoadView follows h8s's 3-step linearizable read order (outbox first, snapshot second)
// so hub-edge queued CLI operations reflect immediately in the UI.
func (b *Bridge) LoadView(ctx context.Context) (View, error) {
	cfg, err := b.LoadSettings()
	if err != nil {
		return View{}, err
	}
	cfg.WebAccounts = nil

	ops, err := b.readOutbox()
	if err != nil {
		return View{}, err
	}
	st, err := b.reader.LoadState(ctx, 0)
	if errors.Is(err, os.ErrNotExist) {
		st = &sdk.State{}
	} else if err != nil {
		return View{}, err
	}

	v := View{
		Settings:         cfg,
		HasSnapshot:      st.HasSnapshot,
		SnapshotRev:      st.Rev,
		PendingRecords:   map[string]int{},
		PendingProposals: map[string]string{},
		PendingCore:      map[string]bool{},
		Core:             map[string]sdk.CoreFile{},
		SlotRules:        slices.Clone(nonNil(st.SlotRules)),
		EventNotes:       slices.Clone(nonNil(st.EventNotes)),
		OpenWorks:        slices.Clone(nonNil(st.OpenWorks)),
		Marks:            nonNil(st.Marks),
		Threads:          nonNil(st.Threads),
		TrunkNodes:       nonNil(st.TrunkNodes),
		Proposals:        []sdk.Proposal{},
	}
	for k, cf := range st.CoreFiles {
		v.Core[k] = cf
	}

	for _, op := range ops {
		if _, done := st.ProcessedOps[op.ID]; done {
			continue
		}
		v.PendingOutbox++
		switch op.Kind {
		case "core_edit":
			var p struct {
				Target  string `json:"target_file"`
				Content string `json:"content"`
				Updated int64  `json:"updated_at"`
			}
			if json.Unmarshal(op.Payload, &p) == nil && p.Target != "" && p.Target != "root.md" {
				v.Core[p.Target] = sdk.CoreFile{
					Name:      p.Target,
					Content:   p.Content,
					UpdatedAt: cmp.Or(p.Updated, op.Created),
				}
				v.PendingCore[p.Target] = true
			}
		case "proposal":
			var p struct {
				TargetID string `json:"target_id"`
				Verdict  string `json:"verdict"`
			}
			if json.Unmarshal(op.Payload, &p) == nil && p.TargetID != "" {
				v.PendingProposals[p.TargetID] = p.Verdict
			}
		case "rule":
			v.PendingRecords["rule"]++
			if op.Origin == "cli" {
				overlayCLIRule(&v.SlotRules, op)
			}
		case "note":
			v.PendingRecords["note"]++
			if op.Origin == "cli" {
				overlayCLINote(&v.EventNotes, op)
			}
		case "handoff":
			v.PendingRecords["handoff"]++
			if op.Origin == "cli" {
				overlayCLIHandoff(&v.OpenWorks, op)
			}
		case "retract":
			v.PendingRecords["retract"]++
			if op.Origin == "cli" {
				overlayCLIRetract(&v.SlotRules, &v.EventNotes, op.Payload)
			}
		}
	}

	for _, p := range st.Proposals {
		if p.Status == "pending" && v.PendingProposals[p.ID] == "" {
			v.Proposals = append(v.Proposals, p)
		}
	}
	return v, nil
}

func overlayCLIRule(rules *[]sdk.SlotRule, op outboxOp) {
	var p struct {
		SlotKey         string `json:"slot_key"`
		Domain          string `json:"domain"`
		Category        string `json:"category"`
		ScopeFilter     string `json:"scope_filter"`
		Statement       string `json:"statement"`
		Premise         string `json:"premise"`
		AuthorityAnchor string `json:"authority_anchor"`
		DecidedAt       int64  `json:"decided_at"`
	}
	if json.Unmarshal(op.Payload, &p) != nil || p.SlotKey == "" {
		return
	}
	if p.ScopeFilter == "" {
		p.ScopeFilter = "*"
	}
	item := sdk.SlotRule{
		SlotKey:         p.SlotKey,
		Domain:          p.Domain,
		Category:        p.Category,
		ScopeFilter:     p.ScopeFilter,
		Statement:       p.Statement,
		Premise:         p.Premise,
		AuthorityAnchor: p.AuthorityAnchor,
		DecidedAt:       cmp.Or(p.DecidedAt, op.Created),
		Active:          true,
	}
	for i := range *rules {
		if (*rules)[i].SlotKey == p.SlotKey {
			(*rules)[i] = item
			return
		}
	}
	*rules = append(*rules, item)
}

func overlayCLINote(notes *[]sdk.EventNote, op outboxOp) {
	var p sdk.EventNote
	if json.Unmarshal(op.Payload, &p) != nil || p.Title == "" {
		return
	}
	if p.ID == "" {
		p.ID = "pending_" + op.ID
	}
	if p.OccurredAt <= 0 {
		p.OccurredAt = op.Created
	}
	*notes = append([]sdk.EventNote{p}, *notes...)
}

func overlayCLIHandoff(works *[]sdk.OpenWork, op outboxOp) {
	var p sdk.OpenWork
	if json.Unmarshal(op.Payload, &p) != nil || p.WorkKey == "" {
		return
	}
	if p.UpdatedAt <= 0 {
		p.UpdatedAt = op.Created
	}
	for i := range *works {
		if (*works)[i].WorkKey == p.WorkKey {
			if p.Status == "done" {
				*works = slices.Delete(*works, i, i+1)
			} else {
				(*works)[i] = p
			}
			return
		}
	}
	if p.Status != "done" {
		*works = append([]sdk.OpenWork{p}, *works...)
	}
}

func overlayCLIRetract(rules *[]sdk.SlotRule, notes *[]sdk.EventNote, payload json.RawMessage) {
	var p struct {
		TargetID string `json:"target_id"`
		Reason   string `json:"reason"`
	}
	if json.Unmarshal(payload, &p) != nil || p.TargetID == "" {
		return
	}
	if slotKey, ok := strings.CutPrefix(p.TargetID, "slot:"); ok {
		for i := range *rules {
			if (*rules)[i].SlotKey == slotKey {
				(*rules)[i].Active = false
			}
		}
		return
	}
	for i := range *notes {
		if (*notes)[i].ID == p.TargetID {
			(*notes)[i].Retracted = true
			(*notes)[i].RetractedReason = p.Reason
		}
	}
}

func (b *Bridge) Status(ctx context.Context) (sdk.StatusReport, error) {
	ops, err := b.readOutbox()
	if err != nil {
		return sdk.StatusReport{}, err
	}
	rep, err := b.reader.Status(ctx)
	if errors.Is(err, os.ErrNotExist) {
		return sdk.StatusReport{TableCounts: map[string]int{}, PendingOutboxCount: len(ops)}, nil
	}
	if err != nil || len(ops) == 0 {
		return rep, err
	}
	ids := make([]string, 0, len(ops))
	for _, op := range ops {
		ids = append(ids, op.ID)
	}
	openingView, err := b.reader.LoadOpeningStateWithReceipts(ctx, 0, "workspace:general", ids...)
	if err != nil {
		return rep, err
	}
	rep.PendingOutboxCount = len(ops) - len(openingView.ProcessedOps)
	return rep, nil
}

func nonNil[T any](s []T) []T {
	if s == nil {
		return []T{}
	}
	return s
}
