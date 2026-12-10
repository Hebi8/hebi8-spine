package syncer

import (
	"github.com/Hebi8/hebi8-spine/internal/outbox"
	"github.com/Hebi8/hebi8-spine/internal/store"
)

const (
	maxSyncRequestBytes  = 32 << 20
	maxSyncResponseBytes = 128 << 20
)

// SyncRequest is the single-shot unidirectional Client -> Hub sync frame
// shared by `h8s stdio-sync` and `h8s serve-sync` (POST /v1/sync).
type SyncRequest struct {
	ClientEpoch string      `json:"client_epoch"`
	ClientRev   int64       `json:"client_rev"`
	Ops         []outbox.Op `json:"ops,omitempty"`
}

// SyncResponse is returned by Hub after zero-lock-contention inbox ingestion.
type SyncResponse struct {
	Meta           store.SnapshotMeta `json:"meta"`
	HasUpdate      bool               `json:"has_update"`
	SnapshotZstB64 string             `json:"snapshot_zst_b64,omitempty"`
	AcceptedOps    int                `json:"accepted_ops"`
}
