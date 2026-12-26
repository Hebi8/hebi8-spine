package outbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/lock"
)

const recentSessionsMaxEntries = 64

// RecentSession is a local-only transient hint stored under $H8S_CACHE_DIR/recent_sessions.json.
// It is never synced or exported to snapshot.db, allowing h8s mcp to resolve local cwd/session
// hints even after outbox.jsonl has been pruned on edge nodes.
type RecentSession struct {
	Generation       int    `json:"generation,omitempty"`
	Resume           bool   `json:"-"` // only an explicit SessionStart resume may reactivate a replaced key
	NodeID           string `json:"node_id"`
	NodeName         string `json:"node_name,omitempty"`
	SessionKey       string `json:"session_key"`
	Host             string `json:"host,omitempty"`
	HostSessionID    string `json:"host_session_id,omitempty"`
	InstanceID       string `json:"instance_id,omitempty"`
	ReplacedBy       string `json:"replaced_by,omitempty"`
	NativeConfirmed  bool   `json:"native_confirmed,omitempty"`
	AmbientNativeKey string `json:"ambient_native_key,omitempty"`
	Cwd              string `json:"cwd,omitempty"`
	Scope            string `json:"scope,omitempty"`
	Domain           string `json:"domain,omitempty"`
	PersonaMode      string `json:"persona_mode"`
	BoundAt          int64  `json:"bound_at"`
	UpdatedAt        int64  `json:"updated_at"`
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

// UpsertRecentSession atomically updates or inserts entry keyed by (node_id, session_key)
// under an exclusive lock on lockPath, retaining at most 64 entries ordered by updated_at DESC.
// Entries with persona_mode == "off" are explicitly persisted so stale interactive hints cannot
// be selected after a session switches to off mode. No fsync is performed to keep hook latency low.
func UpsertRecentSession(lockPath, filePath string, entry RecentSession) error {
	entry.NodeID = strings.TrimSpace(entry.NodeID)
	entry.NodeName = strings.TrimSpace(entry.NodeName)
	entry.SessionKey = strings.TrimSpace(entry.SessionKey)
	entry.Host = strings.TrimSpace(entry.Host)
	entry.HostSessionID = strings.TrimSpace(entry.HostSessionID)
	entry.AmbientNativeKey = strings.TrimSpace(entry.AmbientNativeKey)
	entry.Scope = strings.TrimSpace(entry.Scope)
	entry.Domain = strings.TrimSpace(entry.Domain)
	entry.PersonaMode = strings.TrimSpace(entry.PersonaMode)
	if cwd := strings.TrimSpace(entry.Cwd); cwd != "" {
		entry.Cwd = filepath.Clean(cwd)
	} else {
		entry.Cwd = ""
	}
	if entry.SessionKey == "" {
		return nil
	}
	if entry.UpdatedAt <= 0 {
		entry.UpdatedAt = entry.BoundAt
	}
	if entry.BoundAt <= 0 {
		entry.BoundAt = entry.UpdatedAt
	}

	fl, err := lock.AcquireExclusive(lockPath)
	if err != nil {
		return err
	}
	defer fl.Close()

	entries, err := ReadRecentSessions(filePath)
	if err != nil {
		// Recover cleanly from a corrupt transient cache file.
		entries = nil
	}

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
					// A connection may skip several rotations between tool calls.
					// Keep every observed predecessor linked to the current generation.
					entries[i].ReplacedBy = entry.SessionKey
				}
			}
		}
	}
	if !found {
		entries = append(entries, entry)
	}

	return writeRecentSessions(filePath, entries)
}

// ClaimRecentSession atomically transfers a dead-launcher recent session entry
// to next under lockPath only if the stored entry still matches expected
// (instance, generation, mode, active/unreplaced, confirmed) and no other entry
// has observed the key as an ambient leaked variable or already owns next.InstanceID.
func ClaimRecentSession(lockPath, filePath string, expected, next RecentSession) (bool, error) {
	expected.NodeID = strings.TrimSpace(expected.NodeID)
	expected.SessionKey = strings.TrimSpace(expected.SessionKey)
	next.NodeID = strings.TrimSpace(next.NodeID)
	next.NodeName = strings.TrimSpace(next.NodeName)
	next.SessionKey = strings.TrimSpace(next.SessionKey)
	next.Host = strings.TrimSpace(next.Host)
	next.HostSessionID = strings.TrimSpace(next.HostSessionID)
	next.AmbientNativeKey = strings.TrimSpace(next.AmbientNativeKey)
	next.Scope = strings.TrimSpace(next.Scope)
	next.Domain = strings.TrimSpace(next.Domain)
	next.PersonaMode = strings.TrimSpace(next.PersonaMode)
	if cwd := strings.TrimSpace(next.Cwd); cwd != "" {
		next.Cwd = filepath.Clean(cwd)
	} else {
		next.Cwd = ""
	}
	if expected.SessionKey == "" || next.SessionKey != expected.SessionKey || next.NodeID != expected.NodeID || next.InstanceID == "" {
		return false, nil
	}

	fl, err := lock.AcquireExclusive(lockPath)
	if err != nil {
		return false, err
	}
	defer fl.Close()

	entries, err := ReadRecentSessions(filePath)
	if err != nil {
		return false, nil
	}

	idx := -1
	for i := range entries {
		e := entries[i]
		if e.AmbientNativeKey == expected.SessionKey {
			return false, nil
		}
		if e.NodeID == next.NodeID && e.InstanceID == next.InstanceID && e.ReplacedBy == "" {
			return false, nil
		}
		if e.NodeID == expected.NodeID && e.SessionKey == expected.SessionKey {
			idx = i
		}
	}
	if idx < 0 {
		return false, nil
	}

	cur := entries[idx]
	if cur.InstanceID != expected.InstanceID ||
		cur.Generation != expected.Generation ||
		cur.PersonaMode != expected.PersonaMode ||
		cur.PersonaMode == "off" ||
		cur.ReplacedBy != "" ||
		!cur.NativeConfirmed ||
		cur.HostSessionID != expected.HostSessionID ||
		cur.Scope != expected.Scope ||
		cur.Domain != expected.Domain {
		return false, nil
	}

	next.UpdatedAt = max(next.UpdatedAt, cur.UpdatedAt)
	if cur.BoundAt > 0 && (next.BoundAt <= 0 || cur.BoundAt < next.BoundAt) {
		next.BoundAt = cur.BoundAt
	}
	entries[idx] = next
	if err := writeRecentSessions(filePath, entries); err != nil {
		return false, err
	}
	return true, nil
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
