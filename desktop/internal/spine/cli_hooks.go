package spine

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

var cliHookTargets = []string{"claude", "codex", "antigravity"}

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
// `h8s disable all --dry-run --json` to derive explicit `enabled` state per client,
// and best-effort enriches `h8c_skill` when an h8c binary supporting `disable --dry-run --json` is installed.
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

	var (
		h8cEnabledMap map[string]bool
		hasH8CSkill   bool
	)
	if _, ok := b.resolveInstalledH8CBin(); ok {
		h8cCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		h8cOut, herr := b.runH8C(h8cCtx, "disable", "all", "--dry-run", "--json")
		cancel()
		if herr == nil {
			var h8cDisableDoc struct {
				Clients []cliHookClient `json:"clients"`
			}
			if json.Unmarshal(h8cOut, &h8cDisableDoc) == nil && h8cDisableDoc.Clients != nil {
				h8cEnabledMap = parseDisableEnabledMap(h8cDisableDoc.Clients)
				hasH8CSkill = true
			}
		}
	}

	if rawClients, ok := setupDoc["clients"].([]any); ok {
		for _, item := range rawClients {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name, _ := m["name"].(string)
			norm := strings.ToLower(strings.TrimSpace(name))
			m["enabled"] = enabledMap[norm]
			if hasH8CSkill {
				m["h8c_skill"] = h8cEnabledMap[norm]
			}
		}
	}
	enriched, merr := json.Marshal(setupDoc)
	if merr != nil {
		return setupRaw, nil
	}
	return json.RawMessage(enriched), nil
}

// ApplyCLIHooks executes `h8s <setup|enable|disable> <target> [--dry-run] --json`,
// and when not dry-running best-effort mirrors the action to installed `h8c`.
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
	} else {
		b.hooksMu.Lock()
		defer b.hooksMu.Unlock()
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

	if !req.DryRun {
		if _, ok := b.resolveInstalledH8CBin(); ok {
			h8cCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			h8cOut, herr := b.runH8C(h8cCtx, action, target, "--json")
			cancel()
			var doc map[string]any
			if json.Unmarshal(raw, &doc) == nil && doc != nil {
				if herr != nil {
					doc["h8c_warning"] = herr.Error()
				} else {
					var h8cSummary any
					if uerr := json.Unmarshal(h8cOut, &h8cSummary); uerr == nil {
						doc["h8c"] = h8cSummary
					} else {
						doc["h8c_warning"] = fmt.Sprintf("decode h8c %s output: %v", action, uerr)
					}
				}
				if patched, merr := json.Marshal(doc); merr == nil {
					return json.RawMessage(patched), nil
				}
			}
		}
	}
	return raw, nil
}

// SyncH8CSkillsForEnabledHooks best-effort refreshes already-installed h8c skills
// and enables h8c skills only for CLI clients whose h8s hook is currently enabled.
func (b *Bridge) SyncH8CSkillsForEnabledHooks(ctx context.Context) {
	b.hooksMu.Lock()
	defer b.hooksMu.Unlock()

	if _, ok := b.resolveInstalledH8CBin(); !ok {
		return
	}
	_, _ = b.runH8C(ctx, "setup", "--refresh", "--json")

	disableRaw, err := b.runH8S(ctx, nil, "disable", "all", "--dry-run", "--json")
	if err != nil {
		return
	}
	var disableDoc struct {
		Clients []cliHookClient `json:"clients"`
	}
	if json.Unmarshal(disableRaw, &disableDoc) != nil {
		return
	}
	enabledMap := parseDisableEnabledMap(disableDoc.Clients)
	for _, client := range cliHookTargets {
		if !enabledMap[client] {
			continue
		}
		_, _ = b.runH8C(ctx, "enable", client, "--json")
	}
}
