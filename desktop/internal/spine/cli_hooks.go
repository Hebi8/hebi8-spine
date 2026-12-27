package spine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// CLIHooksRequest describes a setup/enable/disable call against `h8s`.
type CLIHooksRequest struct {
	Action string `json:"action"` // setup | enable | disable
	Target string `json:"target"` // claude | codex | antigravity | all
	DryRun bool   `json:"dry_run"`
}

type cliHookFile struct {
	Path   string `json:"path"`
	Action string `json:"action"`
}

type cliHookClient struct {
	Name    string        `json:"name"`
	Changed bool          `json:"changed"`
	Files   []cliHookFile `json:"files"`
}

func parseDisableEnabledMap(clients []cliHookClient) map[string]bool {
	out := make(map[string]bool, len(clients))
	for _, c := range clients {
		if n := strings.ToLower(strings.TrimSpace(c.Name)); n != "" {
			out[n] = c.Changed || len(c.Files) > 0
		}
	}
	return out
}

// InspectCLIHooks runs `h8s setup all --dry-run --json` combined with
// `h8s disable all --dry-run --json` to derive explicit `enabled` state per client.
func (b *Bridge) InspectCLIHooks(ctx context.Context) (json.RawMessage, error) {
	setupRaw, err := b.ApplyCLIHooks(ctx, CLIHooksRequest{Action: "setup", Target: "all", DryRun: true})
	if err != nil {
		return nil, err
	}
	disableRaw, derr := b.ApplyCLIHooks(ctx, CLIHooksRequest{Action: "disable", Target: "all", DryRun: true})
	if derr != nil {
		return setupRaw, nil
	}
	var setupDoc map[string]any
	if json.Unmarshal(setupRaw, &setupDoc) != nil {
		return setupRaw, nil
	}
	var disableDoc struct {
		Clients []cliHookClient `json:"clients"`
	}
	_ = json.Unmarshal(disableRaw, &disableDoc)
	enabledMap := parseDisableEnabledMap(disableDoc.Clients)
	if rawClients, ok := setupDoc["clients"].([]any); ok {
		for _, item := range rawClients {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name, _ := m["name"].(string)
			m["enabled"] = enabledMap[strings.ToLower(strings.TrimSpace(name))]
		}
	}
	enriched, merr := json.Marshal(setupDoc)
	if merr != nil {
		return setupRaw, nil
	}
	return json.RawMessage(enriched), nil
}

// ApplyCLIHooks executes `h8s <setup|enable|disable> <target> [--dry-run] --json`.
func (b *Bridge) ApplyCLIHooks(ctx context.Context, req CLIHooksRequest) (json.RawMessage, error) {
	action := strings.ToLower(strings.TrimSpace(req.Action))
	switch action {
	case "setup", "enable", "disable":
	default:
		return nil, fmt.Errorf("unsupported cli hooks action %q (expected setup, enable, or disable)", req.Action)
	}
	target := strings.ToLower(strings.TrimSpace(req.Target))
	if target == "" {
		target = "all"
	}
	switch target {
	case "claude", "codex", "antigravity", "all":
	default:
		return nil, fmt.Errorf("unsupported cli hooks target %q (expected claude, codex, antigravity, or all)", req.Target)
	}
	args := []string{action, target}
	if req.DryRun {
		args = append(args, "--dry-run")
	}
	args = append(args, "--json")

	out, err := b.runH8S(ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if err := json.Unmarshal(out, &raw); err != nil {
		return nil, fmt.Errorf("decode h8s %s output: %w", action, err)
	}
	return raw, nil
}
