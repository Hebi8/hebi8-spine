package h8c

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const defaultTimeout = 10 * time.Second
const maxRespBytes = 16 << 20

// Client talks to hebi8XC's local Unix control.sock over HTTP without CGO.
type Client struct {
	socketPath string
	httpClient *http.Client
}

// NewClient constructs a Unix-socket HTTP client for the given control.sock path.
func NewClient(socketPath string) *Client {
	sock := strings.TrimSpace(socketPath)
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			if sock == "" {
				return nil, fmt.Errorf("%w: empty socket path", ErrSocketUnavailable)
			}
			conn, err := dialer.DialContext(ctx, "unix", sock)
			if err != nil {
				if isUnavailable(err) {
					return nil, fmt.Errorf("%w: %v", ErrSocketUnavailable, err)
				}
				return nil, err
			}
			return conn, nil
		},
		DisableKeepAlives: true,
	}
	return &Client{
		socketPath: sock,
		httpClient: &http.Client{Transport: tr, Timeout: defaultTimeout},
	}
}

// SocketPath returns the configured Unix socket path.
func (c *Client) SocketPath() string {
	if c == nil {
		return ""
	}
	return c.socketPath
}

func isUnavailable(err error) bool {
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, syscall.ENOENT) ||
		errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.ENOTSOCK)
}

func (c *Client) doRaw(ctx context.Context, method, path string, query url.Values, body any) (json.RawMessage, error) {
	if c == nil || c.socketPath == "" {
		return nil, ErrSocketUnavailable
	}
	u := "http://h8c" + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		if errors.Is(err, ErrSocketUnavailable) || isUnavailable(err) {
			return nil, fmt.Errorf("%w: %v", ErrSocketUnavailable, err)
		}
		return nil, err
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxRespBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusGone {
		return nil, fmt.Errorf("%w: %s", ErrSessionPurged, strings.TrimSpace(string(data)))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &HTTPError{StatusCode: resp.StatusCode, Message: strings.TrimSpace(string(data))}
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return json.RawMessage(`{}`), nil
	}
	return json.RawMessage(data), nil
}

func (c *Client) Status(ctx context.Context) (RawObject, error) {
	return c.doRaw(ctx, http.MethodGet, "/v1/status", nil, nil)
}

func (c *Client) Peers(ctx context.Context) (RawObject, error) {
	return c.doRaw(ctx, http.MethodGet, "/v1/peers", nil, nil)
}

func (c *Client) Refresh(ctx context.Context) (RawObject, error) {
	return c.doRaw(ctx, http.MethodPost, "/v1/refresh", nil, nil)
}

func (c *Client) Sessions(ctx context.Context, q SessionsQuery) (RawObject, error) {
	vals := url.Values{}
	addStr(vals, "node", q.Node)
	addStr(vals, "agent", q.Agent)
	addStr(vals, "project", q.Project)
	if q.Since > 0 {
		vals.Set("since", strconv.FormatInt(q.Since, 10))
	}
	for _, t := range q.Text {
		if t != "" {
			vals.Add("text", t)
		}
	}
	if q.Limit > 0 {
		vals.Set("limit", strconv.Itoa(q.Limit))
	}
	addStr(vals, "after", q.After)
	return c.doRaw(ctx, http.MethodGet, "/v1/sessions", vals, nil)
}

func (c *Client) Messages(ctx context.Context, q MessagesQuery) (RawObject, error) {
	vals := url.Values{}
	addStr(vals, "node", q.Node)
	addStr(vals, "key", q.Key)
	if q.Around > 0 {
		vals.Set("around", strconv.FormatInt(q.Around, 10))
		if q.Before != nil {
			vals.Set("before", strconv.Itoa(*q.Before))
		}
		if q.AroundAfter != nil {
			vals.Set("after", strconv.Itoa(*q.AroundAfter))
		}
		if q.Rev != nil {
			vals.Set("rev", strconv.FormatInt(*q.Rev, 10))
		}
	} else {
		if q.After > 0 {
			vals.Set("after", strconv.FormatInt(q.After, 10))
		}
		if q.Limit > 0 {
			vals.Set("limit", strconv.Itoa(q.Limit))
		}
	}
	return c.doRaw(ctx, http.MethodGet, "/v1/sessions/messages", vals, nil)
}

func (c *Client) Search(ctx context.Context, q SearchQuery) (RawObject, error) {
	vals := url.Values{}
	if len(q.Terms) > 0 {
		for _, t := range q.Terms {
			if s := strings.TrimSpace(t); s != "" {
				vals.Add("q", s)
			}
		}
	} else {
		addStr(vals, "q", q.Q)
	}
	addStr(vals, "node", q.Node)
	addStr(vals, "agent", q.Agent)
	addStr(vals, "project", q.Project)
	addStr(vals, "tool", q.Tool)
	addStr(vals, "file", q.File)
	addStr(vals, "op", q.Op)
	addStr(vals, "kind", q.Kind)
	addBool(vals, "error", q.Errors)
	addBool(vals, "failed", q.Failed)
	addStr(vals, "since", q.Since)
	addStr(vals, "until", q.Until)
	if q.Limit > 0 {
		vals.Set("limit", strconv.Itoa(q.Limit))
	}
	addBool(vals, "by_session", q.BySession)
	return c.doRaw(ctx, http.MethodGet, "/v1/sessions/search", vals, nil)
}

func (c *Client) Forget(ctx context.Context, node, key string) (RawObject, error) {
	vals := url.Values{}
	addStr(vals, "node", node)
	addStr(vals, "key", key)
	return c.doRaw(ctx, http.MethodPost, "/v1/sessions/forget", vals, nil)
}

func (c *Client) Purged(ctx context.Context, after string, limit int) (RawObject, error) {
	vals := url.Values{}
	addStr(vals, "after", after)
	if limit > 0 {
		vals.Set("limit", strconv.Itoa(limit))
	}
	return c.doRaw(ctx, http.MethodGet, "/v1/sessions/purged", vals, nil)
}

func addStr(vals url.Values, k, v string) {
	if s := strings.TrimSpace(v); s != "" {
		vals.Set(k, s)
	}
}

func addBool(vals url.Values, k string, v *bool) {
	if v != nil {
		vals.Set(k, strconv.FormatBool(*v))
	}
}
