package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/envelope"
)

const CompilerInternalSentinel = envelope.CompilerInternalSentinel

// Generator is the single stateless cold-path structured JSON generation contract (doc 02 §VI.1).
type Generator interface {
	GenerateJSON(ctx context.Context, req Request) (Response, error)
}

// Request models a single-turn structured JSON compilation call.
type Request struct {
	TaskName    string          `json:"task_name"`
	System      string          `json:"system"`
	Prompt      string          `json:"prompt"`
	JSONSchema  json.RawMessage `json:"json_schema"`
	MaxTokens   int             `json:"max_tokens,omitempty"`
	Temperature *float64        `json:"temperature,omitempty"`
}

// Response holds the strict JSON output and model/token audit metadata.
type Response struct {
	RawJSON      []byte
	ModelID      string
	InputTokens  int
	OutputTokens int
}

// EnsureSentinel guarantees that both System and Prompt begin with the non-disableable
// first-line sentinel <!-- h8s:compiler-internal --> before any request leaves the process.
func EnsureSentinel(req Request) Request {
	req.System = ensureFirstLineSentinel(req.System)
	req.Prompt = ensureFirstLineSentinel(req.Prompt)
	return req
}

func ensureFirstLineSentinel(s string) string {
	trimmed := strings.TrimLeft(s, " \t\r\n")
	if strings.HasPrefix(trimmed, CompilerInternalSentinel) {
		return trimmed
	}
	if s == "" {
		return CompilerInternalSentinel
	}
	return CompilerInternalSentinel + "\n" + s
}

// NewGenerator constructs a built-in zero-dependency Generator from LLMConfig ("exec" | "openai_compat").
func NewGenerator(cfg config.LLMConfig, paths config.Paths) (Generator, error) {
	driver := strings.ToLower(strings.TrimSpace(cfg.Driver))
	switch driver {
	case "exec":
		return NewExecGenerator(cfg)
	case "openai_compat":
		return NewOpenAICompatGenerator(cfg, paths)
	case "":
		return nil, fmt.Errorf("llm.driver is not configured (expected exec|openai_compat)")
	default:
		return nil, fmt.Errorf("unsupported llm.driver %q (expected exec|openai_compat)", cfg.Driver)
	}
}
