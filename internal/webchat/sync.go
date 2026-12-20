// Package webchat bridges explicitly enrolled local transcripts to the h8c
// control socket. Only the standalone collector imports this package.
package webchat

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/lock"
	"github.com/Hebi8/hebi8-spine/internal/source"
)

type Event struct {
	ID       string `json:"id"`
	Version  int64  `json:"version"`
	Kind     string `json:"kind"`
	Origin   string `json:"origin"`
	Task     string `json:"task,omitempty"`
	Text     string `json:"text"`
	Observed int64  `json:"observed_ms"`
	Occurred int64  `json:"occurred_ms,omitempty"`
	Legacy   string `json:"legacy,omitempty"`
}

type batch struct {
	Node   string  `json:"node_id"`
	Key    string  `json:"key"`
	Events []Event `json:"events"`
}

type mark struct {
	Hash    string
	Version int64
}

// Only unacknowledged observations retain text on the sender. Replay of a
// committed batch after a lost response uses exactly the same item versions.
type checkpoint struct {
	Seen      map[string]mark
	Pending   []Event
	Forgotten bool
}

type Result struct {
	Enrolled      int `json:"enrolled"`
	Captured      int `json:"captured"`
	Delivered     int `json:"delivered"`
	Forgotten     int `json:"forgotten"`
	Skipped       int `json:"skipped"`
	NativeMatched int `json:"native_matched"`
}

func digest(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }

func (c *checkpoint) add(e Event) {
	e.Text, _ = guard.RedactSecrets(e.Text)
	old := c.Seen[e.ID]
	hash := digest(e.Kind + "\x00" + e.Text + "\x00" + e.Legacy)
	if old.Hash == hash {
		return
	}
	e.Version = old.Version + 1
	c.Seen[e.ID] = mark{hash, e.Version}
	c.Pending = append(c.Pending, e)
}

func (c *checkpoint) save(path string) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, "delivery-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(c); err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

func clientFor(path string) *http.Client {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}
	return &http.Client{Transport: tr, Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

var errForgotten = errors.New("source forgotten")

func send(ctx context.Context, client *http.Client, b batch) error {
	req, err := http.NewRequestWithContext(ctx, "GET", "http://h8c/v1/status", nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	var owner struct {
		ID string `json:"id"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&owner)
	resp.Body.Close()
	if err != nil || resp.StatusCode != 200 || owner.ID != b.Node {
		return errors.New("h8c origin mismatch")
	}
	data, err := json.Marshal(b)
	if err != nil {
		return err
	}
	req, err = http.NewRequestWithContext(ctx, "POST", "http://h8c/v1/sessions/webchat", bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err = client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusGone {
		return errForgotten
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("h8c webchat HTTP %d", resp.StatusCode)
	}
	var ack struct {
		Node  string `json:"node_id"`
		Key   string `json:"key"`
		Count int    `json:"count"`
		Rev   int64  `json:"rev"`
	}
	if err = json.NewDecoder(io.LimitReader(resp.Body, 65536)).Decode(&ack); err != nil {
		return err
	}
	if ack.Node != b.Node || ack.Key != b.Key || ack.Count != len(b.Events) || ack.Rev <= 0 {
		return errors.New("invalid h8c receipt")
	}
	return nil
}

// Run executes one bounded pass with an already observed view.
func Run(ctx context.Context, paths config.Paths, cfg *config.Config, view *View) (Result, error) {
	archives, err := source.EnrolledArchives(paths, cfg)
	if err != nil {
		return Result{}, err
	}
	return deliverAll(ctx, paths, cfg, archives, view, nil)
}

// Collect reads at most the selected Gemini window. A native access error
// must not strand events already captured by the browser.
func Collect(ctx context.Context, paths config.Paths, cfg *config.Config, native bool) (Result, error) {
	archives, err := source.EnrolledArchives(paths, cfg)
	if err != nil {
		return Result{}, err
	}
	var view *View
	if native {
		allowed := map[string]bool{}
		for _, a := range archives {
			if cfg.WebRoute(a.Provider, a.AccountKey).CompilePolicy == "compile" {
				allowed[a.ConversationID] = true
			}
		}
		if len(allowed) > 0 {
			view, err = NativeView(allowed)
		}
	}
	res, deliveryErr := deliverAll(ctx, paths, cfg, archives, view, nil)
	return res, errors.Join(err, deliveryErr)
}

func deliverAll(ctx context.Context, paths config.Paths, cfg *config.Config, archives []config.WebArchive, view *View, trace []Event) (Result, error) {
	var res Result
	if len(archives) == 0 {
		return res, nil
	}
	dir := filepath.Join(paths.DataDir, "webchat-delivery")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return res, err
	}
	fl, err := lock.AcquireExclusive(filepath.Join(dir, "delivery.lock"))
	if err != nil {
		return res, err
	}
	defer fl.Close()
	client := clientFor(source.NewH8CReader(cfg.Source.ControlSock).SockPath())
	defer client.CloseIdleConnections()
	var failures []error
	if view != nil {
		matches := 0
		for _, a := range archives {
			if a.ConversationID == view.Thread {
				matches++
			}
		}
		if matches != 1 {
			view = nil
		}
	}
	for _, a := range archives {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		res.Enrolled++
		path := filepath.Join(dir, digest(a.NodeID+"\x00"+a.Key())+".json")
		if cfg.WebRoute(a.Provider, a.AccountKey).CompilePolicy == "archive_only" {
			res.Skipped++
			continue
		}
		if err := deliver(ctx, paths, a, path, client, view, trace, &res); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", a.Key(), err))
		}
	}
	return res, errors.Join(failures...)
}

func deliver(ctx context.Context, paths config.Paths, a config.WebArchive, path string, client *http.Client, view *View, trace []Event, res *Result) error {
	c := checkpoint{Seen: map[string]mark{}}
	data, err := os.ReadFile(path)
	if err == nil {
		if err = json.Unmarshal(data, &c); err != nil {
			return err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if c.Forgotten {
		res.Forgotten++
		return nil
	}
	turns, err := source.ReadArchivedTurns(paths, a)
	if err != nil {
		return err
	}
	before := len(c.Pending)
	if len(trace) != 0 {
		// The task API owns one explicitly enrolled conversation. Keep the
		// human question ahead of its observations, even on a single flush.
		if len(turns) == 0 || !turns[0].Submitted || turns[0].LocalOnly || digest(turns[0].TurnKey) != trace[0].Task {
			return errors.New("task origin is not a verified first turn")
		}
		c.capture(turns[:1])
		for _, e := range trace {
			c.add(e)
		}
	}
	c.capture(turns)
	if view != nil && view.Thread == a.ConversationID && c.supplement(turns, *view) {
		res.NativeMatched++
	}
	if len(c.Pending) > before {
		if err = c.save(path); err != nil {
			return err
		}
		res.Captured += len(c.Pending) - before
	}
	for len(c.Pending) > 0 {
		n, size := 0, 0
		for _, e := range c.Pending {
			size += len(e.Text)*6 + len(e.Legacy) + 1024
			if n > 0 && (size > 7<<20 || n == 500) {
				break
			}
			n++
		}
		err = send(ctx, client, batch{a.NodeID, a.Key(), c.Pending[:n]})
		if errors.Is(err, errForgotten) {
			res.Forgotten++
			return (&checkpoint{Forgotten: true}).save(path)
		}
		if err != nil {
			return err
		}
		c.Pending = c.Pending[n:]
		if err = c.save(path); err != nil {
			return err
		}
		res.Delivered += n
	}
	return nil
}

// A browser response and a late native reply share a slot only when bound
// to the same user turn. Subsequent responses keep their own message IDs.
func (c *checkpoint) capture(turns []source.ArchivedTurn) {
	prompt := ""
	for _, t := range turns {
		if t.LocalOnly || t.Role != "user" && t.Role != "assistant" {
			prompt = ""
			continue
		}
		if strings.HasPrefix(t.TurnKey, t.Role+":seq-") {
			task := digest(t.TurnKey)
			c.add(Event{ID: digest("gap\x00" + t.Legacy), Task: task, Kind: "gap", Origin: "web",
				Text: "Missing stable turn ID", Observed: t.Observed, Legacy: t.Legacy})
			prompt = ""
			continue
		}
		e := Event{ID: digest(t.TurnKey), Kind: t.Role, Text: t.Text, Observed: t.Observed, Occurred: t.Occurred, Legacy: t.Legacy, Origin: "web"}
		if t.Role == "user" {
			prompt = t.TurnKey
			if !t.Submitted {
				e.Kind = "prompt"
			}
		} else if prompt != "" {
			e.ID = digest("reply\x00" + prompt)
			prompt = ""
		}
		c.add(e)
	}
}
