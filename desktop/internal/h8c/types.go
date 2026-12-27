package h8c

import (
	"encoding/json"
	"errors"
	"fmt"
)

var (
	// ErrSocketUnavailable indicates the hebi8XC control.sock is missing or refused connection.
	ErrSocketUnavailable = errors.New("h8c control socket unavailable")
	// ErrSessionPurged indicates the target session was forgotten/purged (HTTP 410 Gone).
	ErrSessionPurged = errors.New("h8c session purged")
)

// SessionsQuery filters GET /v1/sessions.
type SessionsQuery struct {
	Node    string
	Agent   string
	Project string
	Since   int64
	Text    []string
	Limit   int
	After   string
}

// MessagesQuery filters GET /v1/sessions/messages.
type MessagesQuery struct {
	Node        string
	Key         string
	After       int64
	Limit       int
	Around      int64
	Before      *int
	AroundAfter *int
	Rev         *int64
}

// SearchQuery filters GET /v1/sessions/search.
type SearchQuery struct {
	Q         string
	Terms     []string
	Node      string
	Agent     string
	Project   string
	Tool      string
	File      string
	Op        string
	Kind      string
	Errors    *bool
	Failed    *bool
	Since     string
	Until     string
	Limit     int
	BySession *bool
}

// HTTPError represents a non-2xx JSON/text response from control.sock.
type HTTPError struct {
	StatusCode int
	Message    string
}

func (e *HTTPError) Error() string {
	if e.Message != "" {
		return fmt.Sprintf("h8c http %d: %s", e.StatusCode, e.Message)
	}
	return fmt.Sprintf("h8c http %d", e.StatusCode)
}

// RawObject is a convenience alias for proxied JSON payloads from control.sock.
type RawObject = json.RawMessage
