package compile

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/config"
)

// sourceListWatermark tracks the last observed list-level (updated_at_ms, message_count)
// for a source session so Wake step_count > dialogue_turns or slightly newer updated_at
// never triggers redundant after=0 full re-reads on subsequent compile cycles.
// Stored privately in $H8S_DATA_DIR/source-watermarks.json (never exported to snapshot.db),
// keyed by SHA-256 of (source_id, node_id, session_key) so session keys are never stored in plaintext.
type sourceListWatermark struct {
	UpdatedAtMs  int64 `json:"updated_at_ms"`
	MessageCount int64 `json:"message_count"`
}

type sourceWatermarkStore struct {
	path    string
	entries map[string]sourceListWatermark
	dirty   bool
}

func loadSourceWatermarks(path string) *sourceWatermarkStore {
	ws := &sourceWatermarkStore{
		path:    path,
		entries: make(map[string]sourceListWatermark),
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return ws
	}
	var parsed map[string]sourceListWatermark
	if err := json.Unmarshal(data, &parsed); err == nil && parsed != nil {
		ws.entries = parsed
	}
	return ws
}

func watermarkKey(sourceID, nodeID, sessionKey string) string {
	h := sha256.New()
	h.Write([]byte(sourceID))
	h.Write([]byte{0})
	h.Write([]byte(nodeID))
	h.Write([]byte{0})
	h.Write([]byte(sessionKey))
	return hex.EncodeToString(h.Sum(nil))
}

func (ws *sourceWatermarkStore) Get(sourceID, nodeID, sessionKey string) (sourceListWatermark, bool) {
	if ws == nil {
		return sourceListWatermark{}, false
	}
	v, ok := ws.entries[watermarkKey(sourceID, nodeID, sessionKey)]
	return v, ok
}

func (ws *sourceWatermarkStore) Set(sourceID, nodeID, sessionKey string, updatedAtMs, messageCount int64) {
	if ws == nil {
		return
	}
	k := watermarkKey(sourceID, nodeID, sessionKey)
	next := sourceListWatermark{
		UpdatedAtMs:  updatedAtMs,
		MessageCount: messageCount,
	}
	if prev, ok := ws.entries[k]; ok && prev == next {
		return
	}
	ws.entries[k] = next
	ws.dirty = true
}

func (ws *sourceWatermarkStore) Delete(sourceID, nodeID, sessionKey string) {
	if ws == nil {
		return
	}
	k := watermarkKey(sourceID, nodeID, sessionKey)
	if _, ok := ws.entries[k]; ok {
		delete(ws.entries, k)
		ws.dirty = true
	}
}

func (ws *sourceWatermarkStore) Save() error {
	if ws == nil || !ws.dirty || ws.path == "" {
		return nil
	}
	dir := filepath.Dir(ws.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.Marshal(ws.entries)
	if err != nil {
		return err
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, ".watermarks-*.json.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, ws.path); err != nil {
		return err
	}
	cleanup = false
	ws.dirty = false
	return nil
}

// stage0InputFingerprint snapshots inbox/*.json filenames and local outbox.jsonl size/mtime
// so inter-unit Stage 0 yields only trigger when new inbox files or outbox changes actually arrive.
type stage0InputFingerprint struct {
	inboxFiles  []string
	outboxExist bool
	outboxSize  int64
	outboxMtime int64
}

func captureStage0InputFingerprint(paths config.Paths) stage0InputFingerprint {
	var fp stage0InputFingerprint
	if entries, err := os.ReadDir(paths.InboxDir()); err == nil {
		for _, ent := range entries {
			if ent.IsDir() {
				continue
			}
			name := ent.Name()
			if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
				continue
			}
			fp.inboxFiles = append(fp.inboxFiles, name)
		}
		sort.Strings(fp.inboxFiles)
	}
	if info, err := os.Stat(paths.OutboxFile()); err == nil {
		fp.outboxExist = true
		fp.outboxSize = info.Size()
		fp.outboxMtime = info.ModTime().UnixNano()
	} else if !errors.Is(err, os.ErrNotExist) {
		fp.outboxExist = false
	}
	return fp
}

func (fp stage0InputFingerprint) hasNewInputSince(prev stage0InputFingerprint) bool {
	if fp.outboxExist != prev.outboxExist || fp.outboxSize != prev.outboxSize || fp.outboxMtime != prev.outboxMtime {
		return true
	}
	if len(fp.inboxFiles) == 0 {
		return false
	}
	prevSet := make(map[string]struct{}, len(prev.inboxFiles))
	for _, name := range prev.inboxFiles {
		prevSet[name] = struct{}{}
	}
	for _, name := range fp.inboxFiles {
		if _, ok := prevSet[name]; !ok {
			return true
		}
	}
	return false
}
