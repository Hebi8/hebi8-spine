// This standalone demo exercises a proposed handoff between a visible Gemini
// capture, a durable archive and Spine. Nothing here is loaded by h8s.
package main

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/config"
	_ "modernc.org/sqlite"
)

// A task belongs to a conversation. A turn belongs to the conversation even
// if only one observer can see the task. IDs must be stable across observers.
type Event struct {
	Account  string `json:"account_key"`
	Thread   string `json:"conversation_id"`
	Task     string `json:"task,omitempty"`
	ID       string `json:"id"`
	Version  int64  `json:"version"`
	Order    int64  `json:"order"`
	Kind     string `json:"kind"`
	Text     string `json:"text"`
	Origin   string `json:"origin"`
	Observed int64  `json:"observed_ms"`
	Occurred int64  `json:"occurred_ms,omitempty"`
	Legacy   string `json:"legacy,omitempty"`
}

func (e Event) key() string {
	return fmt.Sprintf("web:%x", sha256.Sum256([]byte("gemini\x00"+e.Account+"\x00"+e.Thread)))
}

func (e Event) turn() bool {
	return e.Kind == "user" || e.Kind == "assistant"
}

func (e Event) validate() error {
	for _, id := range []string{e.Account, e.Thread, e.ID} {
		if err := config.ValidateWebIdentity("gemini", id); err != nil {
			return err
		}
	}
	if e.Version < 1 || e.Order < 0 || e.Observed <= 0 || e.Occurred < 0 || strings.TrimSpace(e.Text) == "" {
		return errors.New("incomplete event")
	}
	switch e.Kind {
	case "user", "assistant":
		if e.Task != "" || e.Origin != "web" && e.Origin != "native" {
			return errors.New("unverified turn")
		}
	case "step", "tool", "result", "permission", "approved", "denied", "error", "retry", "artifact", "receipt", "gap":
		if err := config.ValidateWebIdentity("gemini", e.Task); err != nil {
			return err
		}
		if e.Origin != "web" && e.Origin != "native" && e.Origin != "agent" && e.Origin != "verified" {
			return errors.New("missing evidence source")
		}
	default:
		return errors.New("unknown event kind")
	}
	return nil
}

// Edge and receiver are separate files. The edge sequence is a delivery
// cursor only. Neither receipt order nor wall clocks resolve content edits.
type journal struct {
	*sql.DB
	cfg *config.Config
}

func openJournal(path string, cfg *config.Config) (*journal, error) {
	u := url.URL{Scheme: "file", Path: path}
	db, err := sql.Open("sqlite", u.String()+"?_pragma=recursive_triggers(1)&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_pragma=synchronous(FULL)&_txlock=immediate")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	_, err = db.Exec(`
CREATE TABLE IF NOT EXISTS events (
  n INTEGER PRIMARY KEY AUTOINCREMENT, session TEXT NOT NULL, task TEXT NOT NULL,
  item TEXT NOT NULL, version INTEGER NOT NULL, payload BLOB NOT NULL,
  UNIQUE(session,task,item,version)
);
CREATE TABLE IF NOT EXISTS forgotten (session TEXT PRIMARY KEY);
CREATE TABLE IF NOT EXISTS cursor (slot INTEGER PRIMARY KEY CHECK(slot=1), ack INTEGER NOT NULL);
INSERT INTO cursor VALUES(1,0) ON CONFLICT DO NOTHING;`)
	if err != nil {
		db.Close()
		return nil, err
	}
	return &journal{db, cfg}, nil
}

func (j *journal) allowed(account string) bool {
	return j.cfg.WebRoute("gemini", account).CompilePolicy == "compile"
}

var errConflict = errors.New("conflicting event identity or revision")

// accept returns only after the transaction commits. A forgotten session
// stays forgotten even if another device still has its entire offline queue.
func (j *journal) accept(e Event) error {
	if err := e.validate(); err != nil {
		return err
	}
	if !j.allowed(e.Account) {
		return nil
	}
	tx, err := j.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var gone bool
	if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM forgotten WHERE session=?)", e.key()).Scan(&gone); err != nil || gone {
		return err
	}
	var raw []byte
	err = tx.QueryRow("SELECT payload FROM events WHERE session=? AND task=? AND item=? ORDER BY version DESC LIMIT 1", e.key(), e.Task, e.ID).Scan(&raw)
	if err == nil {
		var prev Event
		if err = json.Unmarshal(raw, &prev); err != nil {
			return err
		}
		if prev.Kind != e.Kind || prev.Order != e.Order || (prev.Version == e.Version && prev.Text != e.Text) {
			return errConflict
		}
		if prev.Version >= e.Version {
			return nil
		}
		// Native edits can arrive without a browser locator or turn time.
		// Keep the first known pointer; a capture timestamp is not a turn time.
		if prev.Legacy != "" {
			e.Legacy = prev.Legacy
		}
		if e.Occurred == 0 {
			e.Occurred = prev.Occurred
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	raw, err = json.Marshal(e)
	if err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO events(session,task,item,version,payload) VALUES(?,?,?,?,?)", e.key(), e.Task, e.ID, e.Version, raw); err != nil {
		return err
	}
	return tx.Commit()
}

func (j *journal) forget(session string) error {
	tx, err := j.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err = tx.Exec("INSERT INTO forgotten VALUES(?) ON CONFLICT DO NOTHING", session); err != nil {
		return err
	}
	if _, err = tx.Exec("DELETE FROM events WHERE session=?", session); err != nil {
		return err
	}
	return tx.Commit()
}

// The transport is injectable so tests can drop a receipt after commit.
// An account switched to archive_only while offline cannot drain old data.
func (j *journal) flush(send func(Event) error) error {
	for {
		var n int64
		var data []byte
		err := j.QueryRow("SELECT n,payload FROM events WHERE n>(SELECT ack FROM cursor) ORDER BY n LIMIT 1").Scan(&n, &data)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		var e Event
		if err = json.Unmarshal(data, &e); err != nil {
			return err
		}
		if j.allowed(e.Account) {
			if err = send(e); err != nil {
				return err
			}
		}
		if _, err = j.Exec("UPDATE cursor SET ack=max(ack,?)", n); err != nil {
			return err
		}
	}
}
