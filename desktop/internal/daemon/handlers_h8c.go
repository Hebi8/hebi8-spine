package daemon

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/Hebi8/hebi8-spine/desktop/internal/h8c"
)

func (s *Server) writeH8CError(w http.ResponseWriter, err error) {
	if errors.Is(err, h8c.ErrSocketUnavailable) {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if errors.Is(err, h8c.ErrSessionPurged) {
		writeError(w, http.StatusGone, err.Error())
		return
	}
	var he *h8c.HTTPError
	if errors.As(err, &he) {
		writeError(w, he.StatusCode, he.Message)
		return
	}
	writeError(w, http.StatusInternalServerError, err.Error())
}

func (s *Server) handleH8CStatus(w http.ResponseWriter, r *http.Request) {
	raw, err := s.h8c.Status(r.Context())
	if err != nil {
		s.writeH8CError(w, err)
		return
	}
	writeRawJSON(w, raw)
}

func (s *Server) handleH8CRefresh(w http.ResponseWriter, r *http.Request) {
	raw, err := s.h8c.Refresh(r.Context())
	if err != nil {
		s.writeH8CError(w, err)
		return
	}
	s.notifyWorkbench("h8c")
	writeRawJSON(w, raw)
}

func (s *Server) handleH8CSessions(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	since, _ := strconv.ParseInt(q.Get("since"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	raw, err := s.h8c.Sessions(r.Context(), h8c.SessionsQuery{
		Node: q.Get("node"), Agent: q.Get("agent"), Project: q.Get("project"),
		Since: since, Text: q["text"], Limit: limit, After: q.Get("after"),
	})
	if err != nil {
		s.writeH8CError(w, err)
		return
	}
	writeRawJSON(w, raw)
}

func (s *Server) handleH8CMessages(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	mq := h8c.MessagesQuery{Node: q.Get("node"), Key: q.Get("key")}
	mq.Limit, _ = strconv.Atoi(q.Get("limit"))
	if q.Has("around") {
		mq.Around, _ = strconv.ParseInt(q.Get("around"), 10, 64)
		if q.Has("before") {
			if n, err := strconv.Atoi(q.Get("before")); err == nil {
				mq.Before = &n
			}
		}
		if q.Has("after") {
			if n, err := strconv.Atoi(q.Get("after")); err == nil {
				mq.AroundAfter = &n
			}
		}
		if q.Has("rev") {
			if n, err := strconv.ParseInt(q.Get("rev"), 10, 64); err == nil {
				mq.Rev = &n
			}
		}
	} else {
		mq.After, _ = strconv.ParseInt(q.Get("after"), 10, 64)
	}
	raw, err := s.h8c.Messages(r.Context(), mq)
	if err != nil {
		s.writeH8CError(w, err)
		return
	}
	writeRawJSON(w, raw)
}

func parseOptBool(raw string) *bool {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	b, err := strconv.ParseBool(raw)
	if err != nil {
		return nil
	}
	return &b
}

func (s *Server) handleH8CSearch(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, _ := strconv.Atoi(q.Get("limit"))
	errFilter := q.Get("error")
	if strings.TrimSpace(errFilter) == "" {
		errFilter = q.Get("errors")
	}
	raw, err := s.h8c.Search(r.Context(), h8c.SearchQuery{
		Terms: q["q"], Node: q.Get("node"), Agent: q.Get("agent"), Project: q.Get("project"),
		Tool: q.Get("tool"), File: q.Get("file"), Op: q.Get("op"), Kind: q.Get("kind"),
		Errors: parseOptBool(errFilter), Failed: parseOptBool(q.Get("failed")),
		Since: q.Get("since"), Until: q.Get("until"), Limit: limit, BySession: parseOptBool(q.Get("by_session")),
	})
	if err != nil {
		s.writeH8CError(w, err)
		return
	}
	writeRawJSON(w, raw)
}

func (s *Server) handleH8CForget(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Node string `json:"node"`
		Key  string `json:"key"`
	}
	if err := readOptionalJSON(w, r, 16*1024, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	node := strings.TrimSpace(body.Node)
	if node == "" {
		node = strings.TrimSpace(r.URL.Query().Get("node"))
	}
	key := strings.TrimSpace(body.Key)
	if key == "" {
		key = strings.TrimSpace(r.URL.Query().Get("key"))
	}
	if key == "" {
		writeError(w, http.StatusBadRequest, "key is required")
		return
	}
	raw, err := s.h8c.Forget(r.Context(), node, key)
	if err != nil {
		s.writeH8CError(w, err)
		return
	}
	s.notifyWorkbench("h8c")
	writeRawJSON(w, raw)
}
