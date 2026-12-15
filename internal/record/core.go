package record

import (
	"fmt"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/guard"
	"github.com/Hebi8/hebi8-spine/internal/outbox"
)

// QueueCoreEdit is shared by the edge CLI and the local web inspector.
// Only compile can promote these edits to core_files and core_diffs.
func QueueCoreEdit(paths config.Paths, cfg *config.Config, node config.NodeIdentity, target, content string, nowMs int64) (string, error) {
	if target != "self.md" && target != "counterpart.md" {
		return "", fmt.Errorf("only self.md and counterpart.md are editable")
	}
	if err := guard.ValidateCoreFile(target, content, cfg.Quotas); err != nil {
		return "", err
	}
	name := node.NodeName
	if name == "" {
		name = node.NodeID
	}
	anchor := fmt.Sprintf("cli://%s@t%d", name, nowMs)
	if err := guard.ValidateAuthorityAnchor(anchor, false); err != nil {
		return "", err
	}
	payload, err := outbox.MarshalPayload(outbox.CoreEditPayload{
		TargetFile: target, Content: content, EvidenceAnchors: []string{anchor}, AuthorModel: "human", UpdatedAt: nowMs,
	})
	if err != nil {
		return "", err
	}
	op := outbox.Op{V: outbox.EnvelopeVersion, OpID: outbox.NewOpID("op"), Kind: outbox.KindCoreEdit, Origin: outbox.OriginCLI, NodeID: node.NodeID, CreatedAt: nowMs, Payload: payload}
	return op.OpID, outbox.Append(paths.OutboxLock(), paths.OutboxFile(), op, true)
}
