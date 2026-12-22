package outbox

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// InboxItem wraps an outbox Op stored on the Hub under $H8S_DATA_DIR/inbox/<op_id>.json.
// ReceivedAt is the Hub receive timestamp in Unix milliseconds, used as the start of
// the 6-hour offline-friendly MCP authority back-binding window (doc 02 §IV.3).
type InboxItem struct {
	ReceivedAt int64 `json:"received_at"`
	Op         Op    `json:"op"`
}

// ValidateOpID checks that an op_id is non-empty and safe for use as a filename inside inbox/.
func ValidateOpID(opID string) error {
	if opID == "" {
		return fmt.Errorf("empty op_id")
	}
	if strings.ContainsAny(opID, `/\`) || strings.Contains(opID, "..") || strings.TrimSpace(opID) != opID {
		return fmt.Errorf("unsafe op_id %q", opID)
	}
	for _, r := range opID {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("control character in op_id %q", opID)
		}
	}
	return nil
}

// InboxPath returns the canonical path for an op inside inboxDir after validating opID.
func InboxPath(inboxDir, opID string) (string, error) {
	if err := ValidateOpID(opID); err != nil {
		return "", err
	}
	return filepath.Join(inboxDir, opID+".json"), nil
}

// WriteInboxOp atomically persists op into inboxDir/<op_id>.json if it does not already exist.
// Uses same-directory temp file + fsync + an exclusive link and NEVER acquires compile.lock.
// Returns written=false when the file already existed (preserving original received_at).
func WriteInboxOp(inboxDir string, op Op, receivedAtMs int64) (written bool, err error) {
	if op.V == 0 {
		op.V = EnvelopeVersion
	}
	dst, err := InboxPath(inboxDir, op.OpID)
	if err != nil {
		return false, err
	}
	if op.Kind == "" {
		return false, fmt.Errorf("op %q missing kind", op.OpID)
	}
	if _, err := os.Stat(dst); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("stat inbox item %s: %w", dst, err)
	}

	if err := os.MkdirAll(inboxDir, 0o700); err != nil {
		return false, fmt.Errorf("mkdir inbox dir: %w", err)
	}
	data, err := json.Marshal(InboxItem{
		ReceivedAt: receivedAtMs,
		Op:         op,
	})
	if err != nil {
		return false, fmt.Errorf("marshal inbox item %q: %w", op.OpID, err)
	}
	data = append(data, '\n')

	tmp, err := os.CreateTemp(inboxDir, ".inbox-*.json.tmp")
	if err != nil {
		return false, fmt.Errorf("create temp inbox file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return false, err
	}
	if err := tmp.Close(); err != nil {
		return false, err
	}
	// Do not let a concurrent retry replace the first received_at.
	if err := os.Link(tmpName, dst); err != nil {
		if errors.Is(err, os.ErrExist) {
			return false, nil
		}
		return false, fmt.Errorf("publish inbox item: %w", err)
	}
	return true, nil
}

// ReadInbox loads all valid *.json items from inboxDir, sorted stably by (Op.CreatedAt, Op.OpID).
func ReadInbox(inboxDir string) ([]InboxItem, error) {
	entries, err := os.ReadDir(inboxDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read inbox dir %s: %w", inboxDir, err)
	}
	var items []InboxItem
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(inboxDir, name))
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("read inbox file %s: %w", name, err)
		}
		var item InboxItem
		if err := json.Unmarshal(raw, &item); err != nil || item.Op.OpID == "" {
			continue
		}
		items = append(items, item)
	}
	sort.SliceStable(items, func(i, j int) bool {
		if items[i].Op.CreatedAt != items[j].Op.CreatedAt {
			return items[i].Op.CreatedAt < items[j].Op.CreatedAt
		}
		return items[i].Op.OpID < items[j].Op.OpID
	})
	return items, nil
}

// RemoveInboxOp deletes inboxDir/<op_id>.json if present.
func RemoveInboxOp(inboxDir, opID string) error {
	dst, err := InboxPath(inboxDir, opID)
	if err != nil {
		return err
	}
	if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
