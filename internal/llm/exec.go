package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
)

const defaultExecTimeoutSec = 90

// ExecGenerator invokes a local CLI or wrapper script over stdin/stdout JSON (doc 02 §VI.2).
// Always injects H8S_MODE=off and first-line <!-- h8s:compiler-internal --> sentinel.
type ExecGenerator struct {
	command []string
	model   string
	timeout time.Duration
}

// NewExecGenerator validates cfg and returns an ExecGenerator.
func NewExecGenerator(cfg config.LLMConfig) (*ExecGenerator, error) {
	if len(cfg.Command) == 0 || strings.TrimSpace(cfg.Command[0]) == "" {
		return nil, fmt.Errorf("llm exec driver requires non-empty llm.command")
	}
	timeoutSec := cfg.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = defaultExecTimeoutSec
	}
	cmdCopy := append([]string(nil), cfg.Command...)
	return &ExecGenerator{
		command: cmdCopy,
		model:   strings.TrimSpace(cfg.Model),
		timeout: time.Duration(timeoutSec) * time.Second,
	}, nil
}

// GenerateJSON executes the configured command, sending Request JSON on stdin and parsing
// strict JSON from stdout (either direct business JSON or wrapper {raw_json, model_id, ...}).
func (g *ExecGenerator) GenerateJSON(ctx context.Context, req Request) (Response, error) {
	req = EnsureSentinel(req)
	payload, err := json.Marshal(req)
	if err != nil {
		return Response{}, fmt.Errorf("marshal exec llm request: %w", err)
	}

	execCtx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()

	cmd := exec.CommandContext(execCtx, g.command[0], g.command[1:]...)
	cmd.WaitDelay = 200 * time.Millisecond
	cmd.Env = withEnvOverride(os.Environ(), "H8S_MODE", "off")
	cmd.Stdin = bytes.NewReader(payload)

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	if err := cmd.Run(); err != nil {
		errText := strings.TrimSpace(stderr.String())
		if len(errText) > 2048 {
			errText = errText[:2048] + "...(truncated)"
		}
		if execCtx.Err() != nil {
			return Response{}, fmt.Errorf("llm exec timed out (%s): %w (stderr: %s)", g.timeout, execCtx.Err(), errText)
		}
		return Response{}, fmt.Errorf("llm exec command failed: %w (stderr: %s)", err, errText)
	}

	return parseExecStdout(stdout.Bytes(), g.model)
}

func parseExecStdout(raw []byte, defaultModel string) (Response, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return Response{}, fmt.Errorf("llm exec returned empty stdout")
	}
	if !json.Valid(trimmed) || trimmed[0] != '{' {
		return Response{}, fmt.Errorf("llm exec stdout is not a valid JSON object")
	}

	var top map[string]json.RawMessage
	if err := json.Unmarshal(trimmed, &top); err != nil {
		return Response{}, fmt.Errorf("decode llm exec stdout object: %w", err)
	}

	if rawField, hasWrapper := top["raw_json"]; hasWrapper && len(bytes.TrimSpace(rawField)) > 0 && !bytes.Equal(bytes.TrimSpace(rawField), []byte("null")) {
		var wrap struct {
			RawJSON      json.RawMessage `json:"raw_json"`
			ModelID      string          `json:"model_id"`
			InputTokens  int             `json:"input_tokens"`
			OutputTokens int             `json:"output_tokens"`
		}
		if err := json.Unmarshal(trimmed, &wrap); err != nil {
			return Response{}, fmt.Errorf("decode llm exec wrapper json: %w", err)
		}
		inner := bytes.TrimSpace(wrap.RawJSON)
		if len(inner) > 0 && inner[0] == '"' {
			var asStr string
			if err := json.Unmarshal(inner, &asStr); err != nil {
				return Response{}, fmt.Errorf("decode llm exec wrapper raw_json string: %w", err)
			}
			inner = bytes.TrimSpace([]byte(asStr))
		}
		if len(inner) == 0 || !json.Valid(inner) || inner[0] != '{' {
			return Response{}, fmt.Errorf("llm exec wrapper raw_json is not a valid JSON object")
		}
		modelID := strings.TrimSpace(wrap.ModelID)
		if modelID == "" {
			modelID = defaultModel
		}
		if modelID == "" {
			modelID = "exec"
		}
		return Response{
			RawJSON:      inner,
			ModelID:      modelID,
			InputTokens:  wrap.InputTokens,
			OutputTokens: wrap.OutputTokens,
		}, nil
	}

	modelID := defaultModel
	if modelID == "" {
		modelID = "exec"
	}
	return Response{
		RawJSON: trimmed,
		ModelID: modelID,
	}, nil
}

func withEnvOverride(env []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env)+1)
	for _, entry := range env {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		out = append(out, entry)
	}
	return append(out, prefix+value)
}
