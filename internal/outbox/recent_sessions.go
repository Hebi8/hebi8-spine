package outbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/lock"
)

const recentSessionsMaxEntries = 64

// RecentSession is a local-only transient hint stored under $H8S_CACHE_DIR/recent_sessions.json.
// It is never synced or exported to snapshot.db, allowing h8s mcp to resolve local cwd/session
// hints even after outbox.jsonl has been pruned on edge nodes.
type RecentSession struct {
	Generation       int      `json:"generation,omitempty"`
	BindNonce        string   `json:"bind_nonce,omitempty"`
	Resume           bool     `json:"-"` // only an explicit SessionStart resume may reactivate a replaced key
	ResetEpochShown  bool     `json:"-"` // true when an epoch-start render explicitly replaces EpochShownIDs
	NodeID           string   `json:"node_id"`
	NodeName         string   `json:"node_name,omitempty"`
	SessionKey       string   `json:"session_key"`
	Host             string   `json:"host,omitempty"`
	HostSessionID    string   `json:"host_session_id,omitempty"`
	InstanceID       string   `json:"instance_id,omitempty"`
	ReplacedBy       string   `json:"replaced_by,omitempty"`
	NativeConfirmed  bool     `json:"native_confirmed,omitempty"`
	AmbientNativeKey string   `json:"ambient_native_key,omitempty"`
	Cwd              string   `json:"cwd,omitempty"`
	Scope            string   `json:"scope,omitempty"`
	Domain           string   `json:"domain,omitempty"`
	PersonaMode      string   `json:"persona_mode"`
	EpochShownIDs    []string `json:"epoch_shown_ids,omitempty"`
	BoundAt          int64    `json:"bound_at"`
	UpdatedAt        int64    `json:"updated_at"`
}

// ReadRecentSessions reads local recent session hints without taking a lock.
// Returns (nil, nil) if the file does not exist.
func ReadRecentSessions(filePath string) ([]RecentSession, error) {
	if strings.TrimSpace(filePath) == "" {
		return nil, nil
	}
	data, err := os.ReadFile(filePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read recent sessions %s: %w", filePath, err)
	}
	if len(strings.TrimSpace(string(data))) == 0 {
		return nil, nil
	}
	var entries []RecentSession
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, fmt.Errorf("decode recent sessions %s: %w", filePath, err)
	}
	return entries, nil
}

func normalizeRecentSession(e RecentSession) RecentSession {
	e.BindNonce = strings.TrimSpace(e.BindNonce)
	e.NodeID = strings.TrimSpace(e.NodeID)
	e.NodeName = strings.TrimSpace(e.NodeName)
	e.SessionKey = strings.TrimSpace(e.SessionKey)
	e.Host = strings.TrimSpace(e.Host)
	e.HostSessionID = strings.TrimSpace(e.HostSessionID)
	e.AmbientNativeKey = strings.TrimSpace(e.AmbientNativeKey)
	e.Scope = strings.TrimSpace(e.Scope)
	e.Domain = strings.TrimSpace(e.Domain)
	e.PersonaMode = strings.TrimSpace(e.PersonaMode)
	if cwd := strings.TrimSpace(e.Cwd); cwd != "" {
		e.Cwd = filepath.Clean(cwd)
	} else {
		e.Cwd = ""
	}
	e.EpochShownIDs = normalizeEpochShownIDs(e.EpochShownIDs)
	return e
}

func normalizeEpochShownIDs(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(ids))
	out := make([]string, 0, len(ids))
	for _, raw := range ids {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func updateRecentSessionsLocked(lockPath, filePath string, allowCorruptRecovery bool, fn func([]RecentSession) ([]RecentSession, bool)) (bool, error) {
	fl, err := lock.AcquireExclusive(lockPath)
	if err != nil {
		return false, err
	}
	defer fl.Close()

	entries, err := ReadRecentSessions(filePath)
	if err != nil {
		if !allowCorruptRecovery {
			return false, nil
		}
		entries = nil
	}
	next, write := fn(entries)
	if !write {
		return false, nil
	}
	if err := writeRecentSessions(filePath, next); err != nil {
		return false, err
	}
	return true, nil
}

// UpsertRecentSession atomically updates or inserts entry keyed by (node_id, session_key)
// under an exclusive lock on lockPath, retaining at most 64 entries ordered by updated_at DESC.
// Entries with persona_mode == "off" are explicitly persisted so stale interactive hints cannot
// be selected after a session switches to off mode. No fsync is performed to keep hook latency low.
func UpsertRecentSession(lockPath, filePath string, entry RecentSession) error {
	entry = normalizeRecentSession(entry)
	if entry.SessionKey == "" {
		return nil
	}
	if entry.UpdatedAt <= 0 {
		entry.UpdatedAt = entry.BoundAt
	}
	if entry.BoundAt <= 0 {
		entry.BoundAt = entry.UpdatedAt
	}

	_, err := updateRecentSessionsLocked(lockPath, filePath, true, func(entries []RecentSession) ([]RecentSession, bool) {
		// A resume is a new piece of evidence, unlike a delayed repeat of
		// an older Hook. It must still belong to the same launcher and logical
		// session, and cannot predate the generation it replaces.
		resume := entry.Resume && entry.PersonaMode == "interactive" && entry.HostSessionID != "" && entry.InstanceID != ""
		if resume {
			for _, old := range entries {
				if old.NodeID == entry.NodeID && old.InstanceID == entry.InstanceID && old.HostSessionID == entry.HostSessionID && old.PersonaMode == "interactive" && old.ReplacedBy == "" && entry.UpdatedAt <= old.UpdatedAt {
					resume = false
					break
				}
			}
		}
		advance := false
		found := false
		for i := range entries {
			if entries[i].NodeID == entry.NodeID && entries[i].SessionKey == entry.SessionKey {
				found = true
				if entry.UpdatedAt > entries[i].UpdatedAt || entry.UpdatedAt == entries[i].UpdatedAt && (entry.PersonaMode == "off" || entries[i].PersonaMode != "off") {
					if entry.Generation == entries[i].Generation && entries[i].BoundAt > 0 && entries[i].BoundAt < entry.BoundAt {
						entry.BoundAt = entries[i].BoundAt
					}
					if entry.Generation == entries[i].Generation && !entry.ResetEpochShown && len(entry.EpochShownIDs) == 0 {
						entry.EpochShownIDs = slices.Clone(entries[i].EpochShownIDs)
					}
					if entry.PersonaMode == "off" {
						// A closing Hook can run with a stripped environment.
						if entry.HostSessionID == "" {
							entry.HostSessionID = entries[i].HostSessionID
						}
						if entry.InstanceID == "" {
							entry.InstanceID = entries[i].InstanceID
						}
					}
					if entry.InstanceID == entries[i].InstanceID && entry.HostSessionID == entries[i].HostSessionID {
						if resume && entries[i].ReplacedBy != "" {
							advance = true
						} else {
							entry.ReplacedBy = entries[i].ReplacedBy
						}
					}
					entries[i] = entry
				}
				break
			}
		}
		if !found || advance {
			// Only a new main Hook for the same logical host session and launcher
			// advances a generation. Re-entry and workers cannot promote themselves.
			if entry.HostSessionID != "" && entry.PersonaMode != "worker" {
				for i, old := range entries {
					if old.SessionKey != entry.SessionKey && old.NodeID == entry.NodeID && old.HostSessionID == entry.HostSessionID && old.InstanceID == entry.InstanceID && old.PersonaMode == "interactive" {
						entries[i].ReplacedBy = entry.SessionKey
					}
				}
			}
		}
		if !found {
			entries = append(entries, entry)
		}
		return entries, true
	})
	return err
}

// ClaimRecentSession atomically transfers a dead-launcher recent session entry
// to next under lockPath only if the stored entry still matches expected and
// neither ambient leak nor an active binding on next.InstanceID conflicts.
func ClaimRecentSession(lockPath, filePath string, expected, next RecentSession) (bool, error) {
	expected = normalizeRecentSession(expected)
	next = normalizeRecentSession(next)
	if expected.SessionKey == "" || next.SessionKey != expected.SessionKey || next.NodeID != expected.NodeID || next.InstanceID == "" {
		return false, nil
	}
	return updateRecentSessionsLocked(lockPath, filePath, false, func(entries []RecentSession) ([]RecentSession, bool) {
		idx := -1
		for i, e := range entries {
			if e.AmbientNativeKey == expected.SessionKey || (e.NodeID == next.NodeID && e.InstanceID == next.InstanceID && e.ReplacedBy == "") {
				return nil, false
			}
			if e.NodeID == expected.NodeID && e.SessionKey == expected.SessionKey {
				idx = i
			}
		}
		if idx < 0 {
			return nil, false
		}
		cur := entries[idx]
		if cur.InstanceID != expected.InstanceID || cur.Generation != expected.Generation ||
			cur.PersonaMode != expected.PersonaMode || cur.PersonaMode == "off" ||
			cur.ReplacedBy != "" || !cur.NativeConfirmed ||
			cur.HostSessionID != expected.HostSessionID || cur.Scope != expected.Scope || cur.Domain != expected.Domain {
			return nil, false
		}
		next.UpdatedAt = max(next.UpdatedAt, cur.UpdatedAt)
		if cur.BoundAt > 0 && (next.BoundAt <= 0 || cur.BoundAt < next.BoundAt) {
			next.BoundAt = cur.BoundAt
		}
		if len(next.EpochShownIDs) == 0 && len(cur.EpochShownIDs) > 0 {
			next.EpochShownIDs = slices.Clone(cur.EpochShownIDs)
		}
		entries[idx] = next
		return entries, true
	})
}

// UpdateRecentSessionEpochShown atomically replaces or appends EpochShownIDs for
// (nodeID, sessionKey) under lockPath without mutating binding generation or launcher ownership.
// If no existing entry is present and fallback carries a non-empty SessionKey, fallback is inserted.
func UpdateRecentSessionEpochShown(lockPath, filePath, nodeID, sessionKey string, ids []string, replace bool, nowMs int64, fallback RecentSession) error {
	nodeID = strings.TrimSpace(nodeID)
	sessionKey = strings.TrimSpace(sessionKey)
	if sessionKey == "" || strings.TrimSpace(filePath) == "" {
		return nil
	}
	cleanIDs := normalizeEpochShownIDs(ids)
	_, err := updateRecentSessionsLocked(lockPath, filePath, true, func(entries []RecentSession) ([]RecentSession, bool) {
		for i := range entries {
			if entries[i].NodeID == nodeID && entries[i].SessionKey == sessionKey {
				if replace {
					entries[i].EpochShownIDs = cleanIDs
				} else {
					merged := make([]string, 0, len(entries[i].EpochShownIDs)+len(cleanIDs))
					merged = append(merged, entries[i].EpochShownIDs...)
					merged = append(merged, cleanIDs...)
					entries[i].EpochShownIDs = normalizeEpochShownIDs(merged)
				}
				if nowMs > entries[i].UpdatedAt {
					entries[i].UpdatedAt = nowMs
				}
				return entries, true
			}
		}
		fb := normalizeRecentSession(fallback)
		if fb.SessionKey == "" {
			return nil, false
		}
		fb.NodeID = nodeID
		fb.SessionKey = sessionKey
		fb.EpochShownIDs = cleanIDs
		if fb.UpdatedAt <= 0 {
			fb.UpdatedAt = nowMs
		}
		if fb.BoundAt <= 0 {
			fb.BoundAt = fb.UpdatedAt
		}
		entries = append(entries, fb)
		return entries, true
	})
	return err
}

func writeRecentSessions(filePath string, entries []RecentSession) error {
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].UpdatedAt != entries[j].UpdatedAt {
			return entries[i].UpdatedAt > entries[j].UpdatedAt
		}
		if entries[i].BoundAt != entries[j].BoundAt {
			return entries[i].BoundAt > entries[j].BoundAt
		}
		return entries[i].SessionKey < entries[j].SessionKey
	})
	if len(entries) > recentSessionsMaxEntries {
		entries = entries[:recentSessionsMaxEntries]
	}

	dir := filepath.Dir(filePath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("mkdir recent sessions dir: %w", err)
	}
	data, err := json.Marshal(entries)
	if err != nil {
		return fmt.Errorf("marshal recent sessions: %w", err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(dir, "recent-sessions-*.json.tmp")
	if err != nil {
		return fmt.Errorf("create temp recent sessions: %w", err)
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
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, filePath); err != nil {
		return fmt.Errorf("rename recent sessions: %w", err)
	}
	cleanup = false
	return nil
}
