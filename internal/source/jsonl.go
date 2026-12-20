package source

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/Hebi8/hebi8-spine/internal/config"
)

// JSONLReader reads standard JSONL transcript files from a local directory,
// emitting provenance anchors of the form jsonl://<rel_path>#L<1-based-line>.
type JSONLReader struct {
	dir      string
	routes   *config.Config
	mu       sync.Mutex
	warnings []string
}

// NewJSONLReader constructs a JSONL directory transcript adapter.
func NewJSONLReader(dir string) *JSONLReader {
	return &JSONLReader{dir: filepath.Clean(dir)}
}

// WithWebRoutes enables compile-time routing. A plain JSONL reader can still
// read archive-only transcripts for local search and indexing.
func (r *JSONLReader) WithWebRoutes(cfg *config.Config) *JSONLReader {
	return &JSONLReader{dir: r.dir, routes: cfg}
}

// SourceID returns "jsonl".
func (r *JSONLReader) SourceID() string { return "jsonl" }

// DrainWarnings returns and clears accumulated non-fatal read/parse warnings.
func (r *JSONLReader) DrainWarnings() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.warnings) == 0 {
		return nil
	}
	out := append([]string(nil), r.warnings...)
	r.warnings = nil
	return out
}

func (r *JSONLReader) recordWarning(msg string) {
	r.mu.Lock()
	r.warnings = append(r.warnings, msg)
	r.mu.Unlock()
}

type jsonlRecord struct {
	LocalOnly   bool   `json:"local_only,omitempty"`
	ArchiveNode string `json:"archive_node,omitempty"`
	WebChatMeta
	ID           int64      `json:"id,omitempty"`
	Seq          *int64     `json:"seq,omitempty"`
	Role         string     `json:"role"`
	Text         string     `json:"text,omitempty"`
	Content      string     `json:"content,omitempty"`
	Time         int64      `json:"time,omitempty"`
	Timestamp    string     `json:"timestamp,omitempty"`
	Kind         string     `json:"kind,omitempty"`
	Sidechain    string     `json:"sidechain,omitempty"`
	Thinking     string     `json:"thinking,omitempty"`
	Calls        []ToolCall `json:"calls,omitempty"`
	Truncated    bool       `json:"truncated,omitempty"`
	CallsDropped int        `json:"calls_dropped,omitempty"`
	Scope        string     `json:"scope,omitempty"`
	ScopeHint    string     `json:"scope_hint,omitempty"`
	App          string     `json:"app,omitempty"`
	ProjectPath  string     `json:"project_path,omitempty"`
	NodeID       string     `json:"node_id,omitempty"`
	NodeName     string     `json:"node_name,omitempty"`
	SessionKey   string     `json:"session_key,omitempty"`
}

// ScanCandidates recursively scans JSONLReader.dir for *.jsonl files updated at or after sinceUnixMs.
func (r *JSONLReader) ScanCandidates(ctx context.Context, sinceUnixMs int64) ([]SessionCandidate, error) {
	if _, err := os.Stat(r.dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("stat jsonl_dir %s: %w", r.dir, err)
	}

	var relPaths []string
	err := filepath.WalkDir(r.dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			if path == r.dir {
				return walkErr
			}
			r.recordWarning(fmt.Sprintf("jsonl: skip unreadable path %s: %v", path, walkErr))
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			return nil
		}
		if d.Type().IsRegular() && strings.HasSuffix(strings.ToLower(d.Name()), ".jsonl") {
			rel, rerr := filepath.Rel(r.dir, path)
			if rerr != nil {
				r.recordWarning(fmt.Sprintf("jsonl: skip path %s: %v", path, rerr))
				return nil
			}
			relPaths = append(relPaths, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk jsonl_dir %s: %w", r.dir, err)
	}
	sort.Strings(relPaths)

	var candidates []SessionCandidate
	for _, rel := range relPaths {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		fullPath := filepath.Join(r.dir, filepath.FromSlash(rel))
		cand, msgs, err := r.readFile(rel, fullPath)
		if err != nil {
			r.recordWarning(fmt.Sprintf("jsonl: skip unreadable file %s: %v", rel, err))
			continue
		}
		if len(msgs) == 0 {
			continue
		}
		if sinceUnixMs > 0 && cand.UpdatedAtMs > 0 && cand.UpdatedAtMs < sinceUnixMs {
			continue
		}
		candidates = append(candidates, cand)
	}
	return candidates, nil
}

// LoadMessages reads messages from the JSONL file referenced by ref.
func (r *JSONLReader) LoadMessages(ctx context.Context, ref SessionRef, afterMsgID int64, fromSeq int64) (MessageBatch, error) {
	if ctx.Err() != nil {
		return MessageBatch{}, ctx.Err()
	}
	rel := strings.TrimSpace(ref.Locator)
	if rel == "" {
		rel = strings.TrimPrefix(strings.TrimSpace(ref.SessionKey), "jsonl:")
	}
	if rel == "" {
		return MessageBatch{Unavailable: true}, fmt.Errorf("%w: empty jsonl locator", ErrSessionUnavailable)
	}
	cleanRel := filepath.ToSlash(filepath.Clean(rel))
	if strings.HasPrefix(cleanRel, "../") || cleanRel == ".." || filepath.IsAbs(rel) {
		return MessageBatch{Unavailable: true}, fmt.Errorf("%w: invalid jsonl locator %q", ErrSessionUnavailable, rel)
	}
	fullPath := filepath.Join(r.dir, filepath.FromSlash(cleanRel))
	info, err := os.Stat(fullPath)
	if err != nil && errors.Is(err, os.ErrNotExist) {
		if unescaped, uerr := url.PathUnescape(cleanRel); uerr == nil && unescaped != cleanRel {
			uClean := filepath.ToSlash(filepath.Clean(unescaped))
			if !strings.HasPrefix(uClean, "../") && uClean != ".." && !filepath.IsAbs(unescaped) {
				uFull := filepath.Join(r.dir, filepath.FromSlash(uClean))
				if uInfo, uStatErr := os.Stat(uFull); uStatErr == nil {
					cleanRel = uClean
					fullPath = uFull
					info = uInfo
					err = nil
				}
			}
		}
	}
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return MessageBatch{Unavailable: true}, fmt.Errorf("%w: jsonl file %q not found", ErrSessionUnavailable, cleanRel)
		}
		return MessageBatch{}, err
	}

	cand, msgs, err := r.readFile(cleanRel, fullPath)
	if err != nil {
		return MessageBatch{}, err
	}
	rev := info.ModTime().UnixMilli()
	if cand.Web != nil {
		rev = cand.Web.Revision
	}
	filtered := make([]RawMessage, 0, len(msgs))
	for _, m := range msgs {
		if afterMsgID > 0 && m.ID <= afterMsgID {
			continue
		}
		if fromSeq > 0 && m.Seq < fromSeq {
			continue
		}
		filtered = append(filtered, m)
	}
	return MessageBatch{
		Messages: filtered,
		Rev:      rev,
		Session:  &cand,
	}, nil
}

// ScanForgotten returns nil for local JSONL files (explicit forget is an h8c control-plane operation).
func (r *JSONLReader) ScanForgotten(ctx context.Context) ([]ForgottenRef, error) {
	return nil, nil
}

func (r *JSONLReader) readFile(relPath, fullPath string) (SessionCandidate, []RawMessage, error) {
	info, err := os.Stat(fullPath)
	if err != nil {
		return SessionCandidate{}, nil, err
	}
	f, err := os.Open(fullPath)
	if err != nil {
		return SessionCandidate{}, nil, err
	}
	defer f.Close()

	br := bufio.NewReaderSize(f, 64*1024)
	var msgs []RawMessage
	var createdMs, updatedMs int64
	nodeID := "local"
	nodeName := "local"
	sessionKey := "jsonl:" + relPath
	var app, projectPath string
	var web *WebLens
	var title, model string

	lineNum := int64(0)
	seqCounter := int64(0)

	prefix := JSONLAnchorPrefix(relPath)

	for {
		rawLine, rerr := br.ReadBytes('\n')
		if len(rawLine) > 0 {
			// Ignore incomplete trailing line without '\n' (in-flight write).
			if errors.Is(rerr, io.EOF) && rawLine[len(rawLine)-1] != '\n' {
				break
			}
			lineNum++
			trimmed := strings.TrimSpace(string(rawLine))
			if trimmed != "" {
				var rec jsonlRecord
				if err := json.Unmarshal([]byte(trimmed), &rec); err != nil {
					r.recordWarning(fmt.Sprintf("jsonl: skip corrupt line %s:%d: %v", relPath, lineNum, err))
					if rerr != nil {
						if errors.Is(rerr, io.EOF) {
							break
						}
						return SessionCandidate{}, nil, fmt.Errorf("read %s: %w", relPath, rerr)
					}
					continue
				}
				if rec.AccountKey != "" && rec.ConversationID != "" && rec.Provider != "" {
					if r.routes != nil && web == nil {
						route := r.routes.WebRoute(rec.Provider, rec.AccountKey)
						if a, owned := r.routes.WebArchiveFor(rec.Provider, rec.AccountKey, rec.ConversationID); (owned && !a.NewOnly) || rec.ArchiveNode != "" || route.CompilePolicy == "archive_only" {
							return SessionCandidate{}, nil, nil
						}
						scope, domain, err := route.Lens(r.routes)
						if err != nil {
							return SessionCandidate{}, nil, err
						}
						web = &WebLens{Scope: scope, Domain: domain, Revision: info.ModTime().UnixNano()}
					}
					app = rec.Provider
					if rec.UpdatedAtMs >= updatedMs {
						title, model, updatedMs = rec.Title, rec.Model, rec.UpdatedAtMs
					}
				}
				if web != nil && rec.LocalOnly {
					// Preserve the pre-existing local-only reader's policy switch.
					// Enrolling a route later cannot backfill private rows via h8c.
					if _, enrolled := r.routes.WebArchiveFor(rec.Provider, rec.AccountKey, rec.ConversationID); enrolled {
						continue
					}
				}
				if rec.Scope == "" {
					rec.Scope = rec.ScopeHint
				}
				if web != nil {
					rec.Scope = web.Scope
				}
				if rec.NodeID != "" && nodeID == "local" {
					nodeID = rec.NodeID
				}
				if rec.NodeName != "" && nodeName == "local" {
					nodeName = rec.NodeName
				}
				if rec.SessionKey != "" && sessionKey == "jsonl:"+relPath {
					sessionKey = rec.SessionKey
				}
				if rec.App != "" && app == "" {
					app = rec.App
				}
				if rec.ProjectPath != "" && projectPath == "" {
					projectPath = rec.ProjectPath
				}

				text := rec.Text
				if text == "" {
					text = rec.Content
				}
				ts := rec.Time
				if ts <= 0 && rec.Timestamp != "" {
					ts = parseRFC3339Ms(rec.Timestamp)
				}
				if ts > 0 {
					if createdMs == 0 || ts < createdMs {
						createdMs = ts
					}
					if ts > updatedMs {
						updatedMs = ts
					}
				}
				seq := seqCounter
				if rec.Seq != nil {
					seq = *rec.Seq
				}
				seqCounter++

				msgID := lineNum
				if rec.ID > 0 {
					msgID = rec.ID
				}

				msgs = append(msgs, RawMessage{
					ID:           msgID,
					Seq:          seq,
					Role:         rec.Role,
					Time:         ts,
					Text:         text,
					Kind:         rec.Kind,
					Sidechain:    rec.Sidechain,
					Thinking:     rec.Thinking,
					Calls:        rec.Calls,
					Truncated:    rec.Truncated,
					CallsDropped: rec.CallsDropped,
					Model:        rec.Model,
					Anchor:       fmt.Sprintf("%s#L%d", prefix, lineNum),
					ScopeHint:    rec.Scope,
				})
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return SessionCandidate{}, nil, fmt.Errorf("read %s: %w", relPath, rerr)
		}
	}

	mtimeMs := info.ModTime().UnixMilli()
	if createdMs == 0 {
		createdMs = mtimeMs
	}
	if updatedMs == 0 {
		updatedMs = mtimeMs
	}

	if web != nil {
		orderWebMessages(msgs)
	}
	cand := SessionCandidate{
		Web:   web,
		Title: title,
		Model: model,
		Ref: SessionRef{
			SourceID:   "jsonl",
			NodeID:     nodeID,
			NodeName:   nodeName,
			SessionKey: sessionKey,
			Locator:    relPath,
		},
		Agent:        "jsonl",
		ProjectPath:  projectPath,
		App:          app,
		Online:       true,
		CreatedAtMs:  createdMs,
		UpdatedAtMs:  updatedMs,
		MessageCount: int64(len(msgs)),
	}
	return cand, msgs, nil
}

// JSONLAnchorPrefix URL-path-escapes each slash-separated segment of relPath and escapes commas
// so filenames containing spaces, brackets, or commas always produce valid no-whitespace anchors.
func JSONLAnchorPrefix(relPath string) string {
	parts := strings.Split(filepath.ToSlash(relPath), "/")
	for i, p := range parts {
		escaped := url.PathEscape(p)
		escaped = strings.ReplaceAll(escaped, ",", "%2C")
		parts[i] = escaped
	}
	return "jsonl://" + strings.Join(parts, "/")
}
