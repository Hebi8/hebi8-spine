package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"path/filepath"
	"sort"
	"strconv"

	"github.com/Hebi8/hebi8-spine/internal/source"
)

// Keep the original row ID for anchors when a revision changes the text.
// Only the newest version is displayed. The preceding versions remain stored.
type item struct {
	Event
	AnchorID int64
	Revision int64
}

func (j *journal) timeline() ([]item, error) {
	rows, err := j.Query(`WITH ranked AS (
 SELECT n,payload,min(n) OVER w AS first_id, max(n) OVER w AS latest
 FROM events WINDOW w AS (PARTITION BY session,task,item)
) SELECT first_id,n,payload FROM ranked WHERE n=latest ORDER BY first_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []item
	for rows.Next() {
		var it item
		var data []byte
		if err := rows.Scan(&it.AnchorID, &it.Revision, &data); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(data, &it.Event); err != nil {
			return nil, err
		}
		if j.allowed(it.Account) {
			out = append(out, it)
		}
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].Order < out[b].Order })
	return out, rows.Err()
}

type thread struct {
	Key      string `json:"key"`
	Node     string `json:"node"`
	NodeID   string `json:"node_id"`
	Agent    string `json:"agent"`
	App      string `json:"app"`
	Updated  string `json:"updated_at"`
	Count    int    `json:"messages"`
	lens     source.WebLens
	messages []source.RawMessage
}

// This local fixture models the read contract, NOT an installed h8c importer.
// Spine reads a frozen archive snapshot over a private Unix socket. Activity
// and permission cards remain searchable evidence outside the human transcript.
type snapshot struct {
	threads   map[string]*thread
	forgotten []source.ForgottenRef
}

func (j *journal) snapshot() (*snapshot, error) {
	items, err := j.timeline()
	if err != nil {
		return nil, err
	}
	s := &snapshot{threads: make(map[string]*thread)}
	for _, it := range items {
		if !it.turn() {
			continue
		}
		key := it.key()
		t := s.threads[key]
		if t == nil {
			scope, domain, err := j.cfg.WebRoute("gemini", it.Account).Lens(j.cfg)
			if err != nil {
				return nil, err
			}
			t = &thread{Key: key, Node: "archive", NodeID: "archive", Agent: "web", App: "gemini", lens: source.WebLens{Scope: scope, Domain: domain}}
			s.threads[key] = t
		}
		if it.Revision > t.lens.Revision {
			t.lens.Revision = it.Revision
			t.Updated = strconv.FormatInt(it.Observed, 10)
		}
		t.messages = append(t.messages, source.RawMessage{ID: it.AnchorID, Seq: int64(t.Count), Role: it.Kind, Text: it.Text, Time: it.Occurred})
		t.Count++
	}
	rows, err := j.Query("SELECT session FROM forgotten")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var key string
		if err = rows.Scan(&key); err != nil {
			return nil, err
		}
		delete(s.threads, key)
		s.forgotten = append(s.forgotten, source.ForgottenRef{NodeID: "archive", NodeName: "archive", SessionKey: key, Purged: true})
	}
	return s, rows.Err()
}

func (s *snapshot) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	enc := json.NewEncoder(w)
	switch r.URL.Path {
	case "/v1/sessions":
		var list []*thread
		for _, t := range s.threads {
			list = append(list, t)
		}
		sort.Slice(list, func(i, j int) bool { return list[i].Key < list[j].Key })
		enc.Encode(map[string]any{"sessions": list})
	case "/v1/sessions/messages":
		q := r.URL.Query()
		t := s.threads[q.Get("key")]
		if t == nil || q.Get("node") != t.NodeID {
			http.NotFound(w, r)
			return
		}
		after, _ := strconv.ParseInt(q.Get("after"), 10, 64)
		start := 0
		if after > 0 {
			for start < len(t.messages) && t.messages[start].ID != after {
				start++
			}
			if start == len(t.messages) {
				http.NotFound(w, r)
				return
			}
			start++
		}
		enc.Encode(map[string]any{"session": t, "messages": t.messages[start:], "rev": t.lens.Revision})
	case "/v1/sessions/purged":
		enc.Encode(map[string]any{"sessions": s.forgotten})
	default:
		http.NotFound(w, r)
	}
}

// Choose exactly one compile path. The default h8c source would also scan
// the local webchats directory. This fixture intentionally owns neither the
// real h8c namespace nor the jsonl watermark.
type archiveReader struct {
	*source.H8CReader
	snap *snapshot
}

func (r archiveReader) SourceID() string { return "web-poc" }
func (r archiveReader) ScanCandidates(ctx context.Context, since int64) ([]source.SessionCandidate, error) {
	list, err := r.H8CReader.ScanCandidates(ctx, since)
	if err != nil {
		return nil, err
	}
	for i := range list {
		t := r.snap.threads[list[i].Ref.SessionKey]
		list[i].Ref.SourceID = r.SourceID()
		list[i].Web = &t.lens
	}
	return list, nil
}

func (s *snapshot) serve(dir string) (archiveReader, func(), error) {
	path := filepath.Join(dir, "fixture.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		return archiveReader{}, nil, fmt.Errorf("open fixture: %w", err)
	}
	server := &http.Server{Handler: s}
	go server.Serve(ln)
	return archiveReader{source.NewH8CReader(path), s}, func() { server.Close() }, nil
}
