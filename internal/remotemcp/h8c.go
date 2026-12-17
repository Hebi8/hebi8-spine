package remotemcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/source"
)

const (
	h8cMaxResponseBytes = 8 << 20
	h8cMaxResultBytes   = 48 << 10
	h8cMaxCallsBytes    = 9 << 10
	h8cMaxFilesBytes    = 1 << 10
)

var (
	h8cUnavailable = errors.New("h8c unavailable")
	h8cInvalid     = errors.New("invalid h8c response")
	h8cTooLarge    = errors.New("h8c result too large, use a smaller limit or a narrower window")
)

func newH8CClient(sock string) *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				var d net.Dialer
				return d.DialContext(ctx, "unix", sock)
			},
			DisableKeepAlives: true,
		},
		Timeout: 15 * time.Second,
		// Only the three fixed read routes may be requested on control.sock.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (s *server) callH8C(ctx context.Context, name string, raw json.RawMessage) (any, error) {
	var path, field string
	var q url.Values
	var err error
	var show h8cShowArgs
	switch name {
	case "h8c_sessions":
		var args h8cSessionsArgs
		if err := decodeH8CArgs(raw, &args); err != nil {
			return nil, err
		}
		path, field = "/v1/sessions", "sessions"
		q, err = args.values("text", args.Text, "", time.Now())
		if err == nil && args.After != "" {
			q.Set("after", args.After)
		}
	case "h8c_search":
		var args h8cSearchArgs
		if err := decodeH8CArgs(raw, &args); err != nil {
			return nil, err
		}
		path, field = "/v1/sessions/search", "hits"
		q, err = args.values(time.Now())
	case "h8c_show":
		if err := decodeH8CArgs(raw, &show); err != nil {
			return nil, err
		}
		path, field = "/v1/sessions/messages", "messages"
		q, err = show.values()
	}
	if err != nil {
		return nil, err
	}
	body, err := s.getH8C(ctx, path, q)
	if err != nil {
		return nil, err
	}
	// Retain the node coverage, revision, cursor and cache metadata exactly,
	// including identifiers that cannot round-trip through float64.
	var page h8cRecord
	if json.Unmarshal(body, &page) != nil || page[field] == nil {
		return nil, h8cInvalid
	}
	if string(page[field]) == "null" {
		page[field] = json.RawMessage("[]")
	}
	if page[field][0] != '[' {
		return nil, h8cInvalid
	}
	if name == "h8c_show" {
		if err := show.trimPage(page); err != nil {
			return nil, err
		}
	} else if len(body) > h8cMaxResultBytes {
		// One session can list hundreds of files. Compact that metadata
		// without dropping rows and invalidating the opaque listing cursor.
		var rows []h8cRecord
		if json.Unmarshal(page[field], &rows) != nil {
			return nil, h8cInvalid
		}
		for _, row := range rows {
			row.trimFiles()
		}
		page[field], _ = json.Marshal(rows)
	}
	result, _ := json.Marshal(page)
	if len(result) > h8cMaxResultBytes {
		return nil, h8cTooLarge
	}
	return json.RawMessage(result), nil
}

type h8cRecord map[string]json.RawMessage

func (r h8cRecord) trimFiles() {
	if len(r["files"]) > h8cMaxFilesBytes {
		delete(r, "files")
		r["files_omitted"] = json.RawMessage("true")
	}
}

func (s *server) getH8C(ctx context.Context, path string, q url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://h8c"+path+"?"+q.Encode(), nil)
	if err != nil {
		return nil, invalidTool
	}
	res, err := s.h8c.Do(req)
	if err != nil {
		// Transport errors include the local socket path and query.
		return nil, h8cUnavailable
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("h8c request failed (HTTP %d)", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, h8cMaxResponseBytes+1))
	if err != nil {
		return nil, h8cUnavailable
	}
	if len(body) > h8cMaxResponseBytes {
		return nil, h8cTooLarge
	}
	return body, nil
}

type h8cMessage struct {
	source.RawMessage
	Usage json.RawMessage `json:"usage,omitempty"`
}

func trimH8CText(s *string, limit int, truncated *bool) {
	if len(*s) > limit {
		*s = strings.ToValidUTF8((*s)[:limit], "")
		*truncated = true
	}
}

func (m h8cMessage) compact() json.RawMessage {
	trimH8CText(&m.Text, 4096, &m.Truncated)
	trimH8CText(&m.Thinking, 2048, &m.Truncated)
	remaining := h8cMaxCallsBytes
	for i := range m.Calls {
		c := &m.Calls[i]
		trimH8CText(&c.Input, 1024, &c.Truncated)
		trimH8CText(&c.Output, 1024, &c.Truncated)
		data, _ := json.Marshal(c)
		if len(data)+1 > remaining && len(c.Files) > 0 {
			c.Files, c.Truncated = nil, true
			data, _ = json.Marshal(c)
		}
		remaining -= len(data) + 1
		if remaining < 0 {
			m.CallsDropped += len(m.Calls) - i
			m.Calls = m.Calls[:i]
			break
		}
	}
	raw, _ := json.Marshal(m)
	return raw
}

func (a h8cShowArgs) trimPage(page h8cRecord) error {
	if len(page["session"]) > h8cMaxFilesBytes {
		var session h8cRecord
		if json.Unmarshal(page["session"], &session) != nil {
			return h8cInvalid
		}
		session.trimFiles()
		page["session"], _ = json.Marshal(session)
	}
	var messages []h8cMessage
	if json.Unmarshal(page["messages"], &messages) != nil {
		return h8cInvalid
	}
	page["messages"] = json.RawMessage("[]")
	header, _ := json.Marshal(page)
	size := len(header)
	rows := make([]json.RawMessage, 0, len(messages))
	ids := make([]int64, 0, len(messages))
	anchor := 0
	for _, m := range messages {
		if !a.All && m.Kind == "meta" {
			continue
		}
		if a.Around != nil && m.ID < *a.Around {
			anchor++
		}
		raw := m.compact()
		size += len(raw) + 1
		rows = append(rows, raw)
		ids = append(ids, m.ID)
	}

	// Keep a contiguous window around the anchor (the first row for forward
	// pages). Reserve space for the updated cursor and has_before flag.
	lo, hi := 0, len(rows)
	anchor = min(anchor, hi-1)
	for size > h8cMaxResultBytes-64 && hi-lo > 1 {
		if anchor-lo > hi-1-anchor {
			size -= len(rows[lo]) + 1
			lo++
		} else {
			hi--
			size -= len(rows[hi]) + 1
		}
	}
	if lo > 0 {
		page["has_before"] = json.RawMessage("true")
	}
	if hi < len(rows) {
		page["next"], _ = json.Marshal(ids[hi-1])
	}
	page["messages"], _ = json.Marshal(rows[lo:hi])
	return nil
}
