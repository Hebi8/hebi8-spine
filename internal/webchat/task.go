package webchat

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/source"
	"github.com/Hebi8/hebi8-spine/internal/syncer"
	"github.com/Hebi8/hebi8-spine/pkg/opening"
	"github.com/Hebi8/hebi8-spine/pkg/spine"
)

// Task is a local pipe, not an HTTP endpoint. Only the opted-in browser
// worker sees the opening; the controller receives counts and a preview ID.
type TaskRequest struct {
	Op       string      `json:"op"`
	Account  string      `json:"account"`
	Inject   bool        `json:"inject"`
	Thread   string      `json:"thread"`
	UserID   string      `json:"userId"`
	Question string      `json:"question"`
	AnswerID string      `json:"answerId"`
	Answer   string      `json:"answer"`
	Events   []TaskEvent `json:"events"`
}

type TaskEvent struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	Text string `json:"text"`
	At   int64  `json:"at"`
}

type TaskLens struct {
	Domain     string                 `json:"domain"`
	XML        string                 `json:"xml,omitempty"`
	Rev        int64                  `json:"rev"`
	Characters int                    `json:"characters"`
	Scope      string                 `json:"scope"`
	Sections   opening.RenderedCounts `json:"sections"`
	Archive    bool                   `json:"archive"`
}

func Task(ctx context.Context, paths config.Paths, cfg *config.Config, in io.Reader, out io.Writer) error {
	var q TaskRequest
	dec := json.NewDecoder(io.LimitReader(in, 8<<20))
	dec.DisallowUnknownFields()
	if dec.Decode(&q) != nil || dec.Decode(new(any)) != io.EOF || !stableAccount(q.Account) {
		return errors.New("invalid web task or account")
	}
	account := cfg.WebRoute("gemini", q.Account)
	archive, ok := cfg.WebArchiveFor("gemini", q.Account, q.Thread)
	enrolled := ok && archive.NewOnly && account.CompilePolicy == "compile"
	enc := json.NewEncoder(out)
	switch q.Op {
	case "preview":
		scope, domain, err := account.Lens(cfg)
		if err != nil {
			return err
		}
		lens := TaskLens{Scope: scope, Domain: domain, Archive: enrolled}
		if q.Inject {
			if account.InjectMode == "off" {
				return errors.New("opening disabled for account")
			}
			now := time.Now()
			r := spine.NewReader(paths, cfg)
			defer r.Close()
			state, err := r.LoadOpeningState(ctx, now.UnixMilli(), scope)
			if err != nil {
				return err
			}
			local := *cfg
			if account.Domain != "" {
				local.ScopeVisibility = map[string][]string{scope: {domain}}
			}
			opts := opening.Options{Scope: scope, Domain: domain, Mode: "interactive", NodeName: config.ResolveNodeIdentity(cfg).NodeName, Now: now, OnlineStatus: syncer.OnlineStatus(paths, cfg, now.UnixMilli())}
			opts.LoadStaticSync(paths.SnapshotDB(), state)
			rendered := opening.Render(&local, state, opts)
			lens.XML, lens.Rev, lens.Sections = rendered.XML, rendered.SnapshotRev, rendered.Sections
			lens.Characters = utf8.RuneCountInString(lens.XML)
		}
		return enc.Encode(lens)
	case "archive":
		if !enrolled {
			return enc.Encode(Result{Skipped: 1})
		}
		archive.ConversationID = q.Thread
		result, err := recordTask(ctx, paths, cfg, archive, q)
		if err != nil {
			return err
		}
		return enc.Encode(result)
	default:
		return errors.New("expected preview or archive")
	}
}

func stableAccount(key string) bool {
	s, ok := strings.CutPrefix(key, "gemini:")
	return ok && len(s) == 32 && strings.Trim(s, "0123456789abcdef") == ""
}

func recordTask(ctx context.Context, paths config.Paths, cfg *config.Config, a config.WebArchive, q TaskRequest) (Result, error) {
	if config.ValidateWebIdentity("gemini", q.Thread) != nil || strings.HasPrefix(q.Thread, "temporary-") || q.UserID == "" || strings.HasPrefix(q.UserID, "seq-") || strings.TrimSpace(q.Question) == "" || (q.AnswerID == "") != (q.Answer == "") || strings.HasPrefix(q.AnswerID, "seq-") {
		return Result{}, errors.New("missing stable web task identity")
	}
	first := source.WebMessage{TurnKey: "user:" + q.UserID, Role: "user", Text: q.Question, Submitted: true, Started: true}
	task := digest(first.TurnKey)
	var trace []Event
	for _, e := range q.Events {
		switch e.Kind {
		case "step", "permission", "approved", "denied", "tool", "result", "error", "retry", "artifact", "receipt", "gap":
		default:
			return Result{}, errors.New("invalid task event kind")
		}
		if e.ID == "" || e.At <= 0 || strings.TrimSpace(e.Text) == "" {
			return Result{}, errors.New("invalid task observation")
		}
		trace = append(trace, Event{ID: digest("task\x00" + task + "\x00" + e.Kind + "\x00" + e.ID), Task: task, Origin: "web", Kind: e.Kind, Text: e.Text, Observed: e.At})
	}
	chat := source.WebChat{WebChatMeta: source.WebChatMeta{Provider: a.Provider, AccountKey: a.AccountKey, ConversationID: q.Thread, UpdatedAtMs: time.Now().UnixMilli()}, Messages: []source.WebMessage{first}}
	if q.Answer != "" {
		chat.Messages = append(chat.Messages, source.WebMessage{TurnKey: "assistant:" + q.AnswerID, Seq: 1, Role: "assistant", Text: q.Answer})
	}
	if _, err := source.SyncTaskChat(paths, cfg, chat, a.NodeID); err != nil {
		return Result{}, err
	}
	return deliverAll(ctx, paths, cfg, []config.WebArchive{a}, nil, trace)
}
