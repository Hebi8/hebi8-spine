package source

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/lock"
)

type WebChat struct {
	WebChatMeta
	Messages []WebMessage `json:"messages"`
}

type WebLens struct {
	Scope, Domain  string
	Revision       int64
	ArchiveOnly    bool
	ExplicitScope  bool
	ExplicitDomain bool
}

type WebChatMeta struct {
	Provider       string `json:"provider"`
	AccountKey     string `json:"account_key"`
	AccountLabel   string `json:"account_label,omitempty"`
	ConversationID string `json:"conversation_id"`
	Title          string `json:"title,omitempty"`
	Model          string `json:"model,omitempty"`
	UpdatedAtMs    int64  `json:"updated_at_ms"`
}

type WebMessage struct {
	ID        WebID  `json:"id,omitempty"`
	TurnKey   string `json:"turn_key,omitempty"`
	Seq       int64  `json:"seq"`
	GlobalSeq bool   `json:"global_seq,omitempty"`
	Role      string `json:"role"`
	Text      string `json:"text"`
	TimeMs    int64  `json:"time_ms,omitempty"`
}

func (m WebMessage) key() string {
	if m.TurnKey != "" {
		return m.TurnKey
	}
	return string(m.ID)
}

// Provider IDs can be strings or integers. Never round them through float64.
type WebID string

func (id *WebID) UnmarshalJSON(b []byte) error {
	if b[0] == '"' {
		return json.Unmarshal(b, (*string)(id))
	}
	var n json.Number
	if err := json.Unmarshal(b, &n); err != nil {
		return err
	}
	*id = WebID(n)
	return nil
}

// An on-disk id is a stable, 1-based line number. turn_key holds the
// provider's identity even when a streaming answer changes in place.
type webLine struct {
	WebChatMeta
	ID      int64  `json:"id"`
	TurnKey string `json:"turn_key"`
	Seq     int64  `json:"seq"`
	Role    string `json:"role"`
	Text    string `json:"text"`
	Time    int64  `json:"time"`
	Scope   string `json:"scope_hint"`
	Domain  string `json:"domain_hint"`
}

var plainSegment = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,119}$`)

// Reserve a separate namespace for opaque IDs and avoid case-fold collisions
// on macOS. Raw account names never need to be interpreted as paths.
func webSegment(key string) string {
	if plainSegment.MatchString(key) {
		return key
	}
	return fmt.Sprintf("_%x", sha256.Sum256([]byte(key)))
}

func (chat WebChat) Validate() error {
	if err := config.ValidateWebIdentity(chat.Provider, chat.AccountKey); err != nil {
		return err
	}
	if err := config.ValidateWebIdentity(chat.Provider, chat.ConversationID); err != nil {
		return err
	}
	if len(chat.Messages) == 0 || chat.UpdatedAtMs < 0 {
		return fmt.Errorf("invalid web conversation")
	}
	for _, m := range chat.Messages {
		if strings.TrimSpace(string(m.ID)) == "" && strings.TrimSpace(m.TurnKey) == "" {
			return fmt.Errorf("message requires id or turn_key")
		}
		if m.Role != "user" && m.Role != "assistant" && m.Role != "system" && m.Role != "tool" {
			return fmt.Errorf("invalid web message role")
		}
		if m.Seq < 0 || m.TimeMs < 0 {
			return fmt.Errorf("invalid web message sequence or time")
		}
	}
	return nil
}

// SyncWebChat serializes read/merge/write across tabs and bridge processes.
// Only an edit replaces the file. A pure suffix is one O_APPEND write.
func SyncWebChat(paths config.Paths, cfg *config.Config, chat WebChat) (int, error) {
	if err := chat.Validate(); err != nil {
		return 0, err
	}
	route := cfg.WebRoute(chat.Provider, chat.AccountKey)
	scope, domain, err := route.Lens(cfg)
	if err != nil {
		return 0, err
	}
	fl, err := lock.AcquireExclusive(filepath.Join(paths.DataDir, "webchats.lock"))
	if err != nil {
		return 0, err
	}
	defer fl.Close()

	if err := os.MkdirAll(paths.WebChatsDir(), 0700); err != nil {
		return 0, err
	}
	root, err := os.OpenRoot(paths.WebChatsDir())
	if err != nil {
		return 0, err
	}
	defer root.Close()
	dir := filepath.Join(chat.Provider, webSegment(chat.AccountKey))
	if err := root.MkdirAll(dir, 0700); err != nil {
		return 0, err
	}
	dst := filepath.Join(dir, webSegment(chat.ConversationID)+".jsonl")
	data, err := root.ReadFile(dst)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return 0, err
	}

	var lines []webLine
	index := make(map[string]int)
	for raw := range bytes.Lines(data) {
		var line webLine
		if err := json.Unmarshal(raw, &line); err != nil {
			return 0, fmt.Errorf("read webchat line %d: %w", len(lines)+1, err)
		}
		index[line.TurnKey] = len(lines)
		lines = append(lines, line)
	}
	firstNew := len(lines)
	direct := useWindowSeq(lines, chat.Messages)
	replace := firstNew == 0 || !bytes.HasSuffix(data, []byte{'\n'})
	changed := 0
	now := time.Now().UnixMilli()
	for _, m := range chat.Messages {
		key := m.key()
		i, exists := index[key]
		if !exists {
			i = len(lines)
			index[key] = i
			lines = append(lines, webLine{})
		}
		prev := lines[i]
		if exists {
			if prev.Role != m.Role {
				return 0, fmt.Errorf("turn changed role")
			}
			if !direct {
				m.Seq = prev.Seq
			}
			if prev.Text == m.Text && prev.Seq == m.Seq {
				continue
			}
			if chat.UpdatedAtMs > 0 && chat.UpdatedAtMs < prev.UpdatedAtMs {
				continue
			}
			replace = replace || i < firstNew
		}
		at := m.TimeMs
		if at == 0 {
			at = prev.Time
		}
		if at == 0 {
			at = chat.UpdatedAtMs
		}
		if at == 0 {
			at = now
		}
		row := webLine{WebChatMeta: chat.WebChatMeta, ID: int64(i + 1), TurnKey: key, Seq: m.Seq, Role: m.Role, Text: m.Text, Time: at, Scope: scope, Domain: domain}
		if row.UpdatedAtMs == 0 {
			row.UpdatedAtMs = at
		}
		lines[i] = row
		changed++
	}
	if changed == 0 {
		return 0, nil
	}
	if !direct && firstNew > 0 && len(lines) > firstNew && alignWebWindow(lines, firstNew, index, chat.Messages) {
		replace = true
	}
	if !replace {
		lines = lines[firstNew:]
	}
	var payload bytes.Buffer
	enc := json.NewEncoder(&payload)
	enc.SetEscapeHTML(false)
	for _, line := range lines {
		if err := enc.Encode(line); err != nil {
			return 0, err
		}
	}
	name, flags := dst, os.O_WRONLY|os.O_APPEND
	if replace {
		name, flags = dst+"."+rand.Text()+".tmp", os.O_WRONLY|os.O_CREATE|os.O_EXCL
	}
	f, err := root.OpenFile(name, flags, 0600)
	if err != nil {
		return 0, err
	}
	if replace {
		defer root.Remove(name)
	}
	_, err = f.Write(payload.Bytes())
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return 0, err
	}
	if closeErr != nil {
		return 0, closeErr
	}
	if replace {
		err = root.Rename(name, dst)
	}
	return changed, err
}

// A window covering every stored turn can correct the provisional order of
// disjoint fragments. A partial window needs absolute indices, and those must
// not collide with slots assigned to earlier, unindexed turns outside it.
func useWindowSeq(lines []webLine, window []WebMessage) bool {
	global := !slices.ContainsFunc(window, func(m WebMessage) bool { return !m.GlobalSeq })
	if !global && len(window) < len(lines) {
		return false
	}
	positions := make(map[int64]bool, len(window))
	keys := make(map[string]bool, len(window))
	for _, m := range window {
		positions[m.Seq] = true
		keys[m.key()] = true
	}
	for _, line := range lines {
		if global && positions[line.Seq] && !keys[line.TurnKey] {
			return false
		}
		if !global && (!keys[line.TurnKey] || !positions[line.Seq]) {
			return false
		}
	}
	return len(positions) == len(window)
}

// Local seq values only order the visible window. Insert new runs beside a
// shared turn, or at the end if the window supplies no earlier timestamp.
// Work on pointers in logical order so physical JSONL anchors never move.
func alignWebWindow(lines []webLine, firstNew int, index map[string]int, window []WebMessage) bool {
	old := make([]*webLine, firstNew)
	for i := range old {
		old[i] = &lines[i]
	}
	slices.SortStableFunc(old, func(a, b *webLine) int { return cmp.Compare(a.Seq, b.Seq) })
	position := make(map[string]int, firstNew)
	for i, line := range old {
		position[line.TurnKey] = i
	}
	window = slices.Clone(window)
	slices.SortStableFunc(window, func(a, b WebMessage) int { return cmp.Compare(a.Seq, b.Seq) })
	// A prefix belongs before the first shared turn. Subsequent runs
	// follow the most recent shared turn, even in a partial transcript.
	slot := -1
	for _, m := range window {
		if i, ok := position[m.key()]; ok {
			slot = i
			break
		}
	}
	inserts := make(map[int][]*webLine)
	for _, m := range window {
		if i, ok := position[m.key()]; ok {
			slot = i + 1
			continue
		}
		at := slot
		if at < 0 {
			at = len(old)
			if m.TimeMs > 0 {
				for i, line := range old {
					if m.TimeMs < line.Time {
						at = i
						break
					}
				}
			}
		}
		inserts[at] = append(inserts[at], &lines[index[m.key()]])
	}
	var next int64
	changed := false
	for i := 0; i <= len(old); i++ {
		for _, line := range inserts[i] {
			line.Seq = next
			next++
		}
		if i < len(old) {
			if old[i].Seq < next {
				old[i].Seq = next
				changed = true
			}
			next = old[i].Seq + 1
		}
	}
	return changed
}

// Keep anchors tied to physical lines even if a history backfill supplies
// earlier turns after a later part of the conversation was already captured.
func orderWebMessages(msgs []RawMessage) {
	slices.SortStableFunc(msgs, func(a, b RawMessage) int {
		return cmp.Compare(a.Seq, b.Seq)
	})
	for i := range msgs {
		msgs[i].ID = int64(i + 1)
		if i > 0 && msgs[i].Seq <= msgs[i-1].Seq {
			msgs[i].Seq = msgs[i-1].Seq + 1
		}
	}
}
