package spine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	sdk "github.com/Hebi8/hebi8-spine/pkg/spine"
)

var ErrConflict = errors.New("core file changed since loaded; reload before saving")

type CompileResult struct {
	Topology string `json:"topology,omitempty"`
	Output   string `json:"output"`
}

func (b *Bridge) runH8S(ctx context.Context, extraEnv []string, args ...string) ([]byte, error) {
	paths := b.Paths()
	cmd := exec.CommandContext(ctx, paths.H8SBin, args...)
	configureProcessGroup(cmd)
	env := append(os.Environ(),
		"H8S_CONFIG_DIR="+paths.H8SConfigDir,
		"H8S_DATA_DIR="+paths.H8SDataDir,
		"H8S_CACHE_DIR="+paths.H8SCacheDir,
	)
	cmd.Env = append(env, extraEnv...)
	out, err := cmd.Output()
	if ee, ok := err.(*exec.ExitError); ok {
		msg := strings.TrimSpace(string(ee.Stderr))
		if msg == "" {
			msg = strings.TrimSpace(string(out))
		}
		return nil, fmt.Errorf("h8s %s: %w: %s", strings.Join(args, " "), err, msg)
	}
	return out, err
}

func isExecutableFile(p string) bool {
	if strings.TrimSpace(p) == "" {
		return false
	}
	st, err := os.Stat(p)
	return err == nil && !st.IsDir() && st.Mode()&0o111 != 0
}

func (b *Bridge) resolveInstalledH8CBin() (string, bool) {
	cand := strings.TrimSpace(b.H8CBin())
	if cand == "" {
		return "", false
	}
	if filepath.IsAbs(cand) || strings.ContainsRune(cand, filepath.Separator) {
		if isExecutableFile(cand) {
			return cand, true
		}
		return "", false
	}
	if found, err := exec.LookPath(cand); err == nil && isExecutableFile(found) {
		return found, true
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		fallback := filepath.Join(home, ".local", "bin", cand)
		if isExecutableFile(fallback) {
			return fallback, true
		}
	}
	return "", false
}

func (b *Bridge) runH8C(ctx context.Context, args ...string) ([]byte, error) {
	binPath, ok := b.resolveInstalledH8CBin()
	if !ok {
		return nil, os.ErrNotExist
	}
	cmd := exec.CommandContext(ctx, binPath, args...)
	configureProcessGroup(cmd)
	out, err := cmd.Output()
	if ee, ok := err.(*exec.ExitError); ok {
		msg := strings.TrimSpace(string(ee.Stderr))
		if msg == "" {
			msg = strings.TrimSpace(string(out))
		}
		return nil, fmt.Errorf("h8c %s: %w: %s", strings.Join(args, " "), err, msg)
	}
	return out, err
}

// Opening delegates opening rendering to `h8s open --format json`, passing explicit --domain=<val>
// so ambient H8S_DOMAIN in the daemon environment never leaks into another lens.
func (b *Bridge) Opening(ctx context.Context, scope, domain, mode, tier string) (map[string]any, error) {
	if scope == "" {
		scope = "workspace:general"
	}
	if mode == "" {
		mode = "interactive"
	}
	if tier == "" {
		tier = "full"
	}
	out, err := b.runH8S(ctx, []string{"H8S_SCOPE=" + scope},
		"open",
		"--format", "json",
		"--scope", scope,
		"--domain="+domain,
		"--mode", mode,
		"--tier", tier,
	)
	if err != nil {
		return nil, err
	}
	var payload map[string]any
	if err := json.Unmarshal(out, &payload); err != nil {
		return nil, err
	}
	if xml, ok := payload["xml"].(string); ok {
		payload["characters"] = utf8.RuneCountInString(xml)
	}
	return payload, nil
}

// Recall delegates directly to `h8s recall --json` so scope_visibility, lexicon expansion,
// supersedes_id gating, and queued outbox overlays stay single-truth in hebi8-spine.
func (b *Bridge) Recall(ctx context.Context, query, domain, scope string) (sdk.RecallResult, error) {
	_, snapErr := os.Stat(b.paths.H8SSnapshotDB())
	_, outErr := os.Stat(b.paths.H8SOutboxFile())
	if errors.Is(snapErr, os.ErrNotExist) && errors.Is(outErr, os.ErrNotExist) {
		return sdk.RecallResult{
			Query:          query,
			VisibleDomains: []string{},
			Rules:          []sdk.SlotRule{},
			OpenWorks:      []sdk.OpenWork{},
			Marks:          []sdk.Mark{},
			Notes:          []sdk.EventNote{},
		}, nil
	}

	wsScope := strings.TrimSpace(scope)
	if wsScope == "" {
		wsScope = "workspace:general"
	}
	args := []string{"recall", "--json"}
	if strings.TrimSpace(scope) != "" {
		args = append(args, "--scope="+strings.TrimSpace(scope))
	}
	if strings.TrimSpace(domain) != "" {
		args = append(args, "--domain="+strings.TrimSpace(domain))
	}
	if strings.TrimSpace(query) != "" {
		args = append(args, query)
	}

	out, err := b.runH8S(ctx, []string{"H8S_SCOPE=" + wsScope, "H8S_DOMAIN="}, args...)
	if err != nil {
		return sdk.RecallResult{}, err
	}
	var res sdk.RecallResult
	if err := json.Unmarshal(out, &res); err != nil {
		return sdk.RecallResult{}, err
	}
	res.VisibleDomains = nonNil(res.VisibleDomains)
	res.Rules = nonNil(res.Rules)
	res.OpenWorks = nonNil(res.OpenWorks)
	res.Marks = nonNil(res.Marks)
	res.Notes = nonNil(res.Notes)
	return res, nil
}

type RecordRequest struct {
	Action string            `json:"action"`
	Fields map[string]string `json:"fields"`
}

var allowedRecordFields = map[string][]string{
	"proposal": {"target_id", "verdict", "expected_created_at", "reason"},
	"rule":     {"slot_key", "category", "scope_filter", "statement", "premise", "anchor"},
	"note":     {"kind", "status_tag", "title", "decision", "tech_why", "pain_summary", "premise", "supersedes_id", "anchor"},
	"handoff":  {"work_key", "summary", "next_step", "status", "actor"},
	"retract":  {"target_id", "reason"},
}

func (b *Bridge) lookupProcessedOp(ctx context.Context, opID string) (status string, reason string, found bool) {
	if strings.TrimSpace(opID) == "" {
		return "", "", false
	}
	st, err := b.reader.LoadOpeningStateWithReceipts(ctx, 0, "workspace:general", opID)
	if err != nil {
		return "", "", false
	}
	entry, ok := st.ProcessedOps[opID]
	if !ok {
		return "", "", false
	}
	return entry.Status, entry.Reason, true
}

func (b *Bridge) Record(ctx context.Context, req RecordRequest) (json.RawMessage, error) {
	actionFields, ok := allowedRecordFields[req.Action]
	if !ok {
		return nil, fmt.Errorf("unsupported record action %q", req.Action)
	}
	args := []string{"record", req.Action, "--json"}
	allKeys := append([]string{"scope", "domain", "human_quote"}, actionFields...)
	for _, k := range allKeys {
		if val := req.Fields[k]; val != "" {
			args = append(args, "--"+strings.ReplaceAll(k, "_", "-")+"="+val)
		}
	}
	raw, err := b.runH8S(ctx, nil, args...)
	if err != nil {
		return nil, err
	}
	var receipt struct {
		OpID   string `json:"op_id"`
		Status string `json:"status"`
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return nil, err
	}
	if receipt.Status == "rejected" {
		return nil, fmt.Errorf("h8s rejected record: %s", receipt.Reason)
	}
	_, syncErr := b.Sync(ctx)
	if status, reason, found := b.lookupProcessedOp(ctx, receipt.OpID); found && status == "rejected" {
		return nil, fmt.Errorf("h8s rejected record: %s", reason)
	}
	if syncErr != nil {
		var obj map[string]any
		if uerr := json.Unmarshal(raw, &obj); uerr == nil && obj != nil {
			obj["queued_outbox"] = true
			obj["sync_warning"] = syncErr.Error()
			if patched, merr := json.Marshal(obj); merr == nil {
				return json.RawMessage(patched), nil
			}
		}
		return json.RawMessage(raw), nil
	}
	return json.RawMessage(raw), nil
}

type CoreEditRequest struct {
	Target            string `json:"target_file"`
	Content           string `json:"content"`
	ExpectedUpdatedAt *int64 `json:"expected_updated_at"`
}

// EditCore verifies expected_updated_at against the merged snapshot+outbox view
// and delegates to `h8s core edit` without forcing --apply (preserving hub-edge outbox routing).
func (b *Bridge) EditCore(ctx context.Context, req CoreEditRequest) (string, error) {
	if (req.Target != "self.md" && req.Target != "counterpart.md") || req.ExpectedUpdatedAt == nil {
		return "", errors.New("core edit requires self.md or counterpart.md and expected_updated_at")
	}

	b.editMu.Lock()
	defer b.editMu.Unlock()

	view, err := b.LoadView(ctx)
	if err != nil {
		return "", err
	}
	if view.Core[req.Target].UpdatedAt != *req.ExpectedUpdatedAt {
		return "", ErrConflict
	}

	tmp, err := os.CreateTemp("", "spine-core-*.md")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	_, werr := tmp.WriteString(req.Content)
	cerr := tmp.Close()
	if werr != nil {
		return "", werr
	}
	if cerr != nil {
		return "", cerr
	}

	out, err := b.runH8S(ctx, nil, "core", "edit", "--target", req.Target, "--file", tmp.Name())
	return strings.TrimSpace(string(out)), err
}

func (b *Bridge) Sync(ctx context.Context) (string, error) {
	out, err := b.runH8S(ctx, nil, "sync")
	return strings.TrimSpace(string(out)), err
}

func (b *Bridge) SyncRemoteOnly(ctx context.Context) (string, error) {
	out, err := b.runH8S(ctx, nil, "sync", "--quiet", "--remote-only")
	return strings.TrimSpace(string(out)), err
}

// Compile invokes `h8s compile` in local topology or `h8s sync` in hub-edge topology.
func (b *Bridge) Compile(ctx context.Context, flags ...string) (CompileResult, error) {
	b.compileMu.Lock()
	defer b.compileMu.Unlock()

	cfg, err := b.LoadSettings()
	if err != nil {
		return CompileResult{}, err
	}
	topo := strings.ToLower(strings.TrimSpace(cfg.Topology))
	if topo == "" {
		topo = "local"
	}
	isDryRun := slices.Contains(flags, "--dry-run")
	if topo == "hub-edge" {
		if isDryRun {
			return CompileResult{
				Topology: topo,
				Output:   "hub-edge topology: compilation runs on the Hub; trigger sync to push local outbox and pull latest snapshot.",
			}, nil
		}
		out, err := b.Sync(ctx)
		if err != nil {
			return CompileResult{}, err
		}
		return CompileResult{Topology: topo, Output: out}, nil
	}

	args := append([]string{"compile"}, flags...)
	out, err := b.runH8S(ctx, nil, args...)
	if err != nil {
		return CompileResult{}, err
	}
	return CompileResult{Topology: topo, Output: strings.TrimSpace(string(out))}, nil
}
