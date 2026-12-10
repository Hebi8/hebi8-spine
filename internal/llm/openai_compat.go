package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/config"
)

const (
	defaultOpenAITimeoutSec = 60
	maxOpenAIResponseBytes  = 8 << 20
)

// OpenAICompatGenerator calls any OpenAI-compatible /chat/completions endpoint with strict json_schema
// using only Go standard library net/http (doc 02 §VI.2).
type OpenAICompatGenerator struct {
	baseURL    string
	model      string
	apiKeyEnv  string
	keyFile    string
	httpClient *http.Client
}

// NewOpenAICompatGenerator constructs an OpenAI-compatible HTTP generator.
func NewOpenAICompatGenerator(cfg config.LLMConfig, paths config.Paths) (*OpenAICompatGenerator, error) {
	baseURL := strings.TrimRight(strings.TrimSpace(cfg.BaseURL), "/")
	if baseURL == "" {
		return nil, fmt.Errorf("llm openai_compat driver requires llm.base_url")
	}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		return nil, fmt.Errorf("llm openai_compat driver requires llm.model")
	}
	timeoutSec := cfg.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = defaultOpenAITimeoutSec
	}
	return &OpenAICompatGenerator{
		baseURL:   baseURL,
		model:     model,
		apiKeyEnv: strings.TrimSpace(cfg.APIKeyEnv),
		keyFile:   paths.LLMKeyFile(),
		httpClient: &http.Client{
			Timeout: time.Duration(timeoutSec) * time.Second,
		},
	}, nil
}

type chatMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type jsonSchemaFormat struct {
	Name   string          `json:"name"`
	Strict bool            `json:"strict"`
	Schema json.RawMessage `json:"schema"`
}

type responseFormat struct {
	Type       string           `json:"type"`
	JSONSchema jsonSchemaFormat `json:"json_schema"`
}

type chatCompletionRequest struct {
	Model          string          `json:"model"`
	Messages       []chatMessage   `json:"messages"`
	ResponseFormat *responseFormat `json:"response_format,omitempty"`
	MaxTokens      int             `json:"max_tokens,omitempty"`
	Temperature    *float64        `json:"temperature,omitempty"`
}

type chatCompletionResponse struct {
	Model   string `json:"model"`
	Choices []struct {
		Message struct {
			Content string `json:"content"`
		} `json:"message"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

// GenerateJSON posts a chat completion request with strict json_schema and validates the JSON response.
func (g *OpenAICompatGenerator) GenerateJSON(ctx context.Context, req Request) (Response, error) {
	req = EnsureSentinel(req)

	bodyReq := chatCompletionRequest{
		Model: g.model,
		Messages: []chatMessage{
			{Role: "system", Content: req.System},
			{Role: "user", Content: req.Prompt},
		},
		MaxTokens:   req.MaxTokens,
		Temperature: req.Temperature,
	}
	if len(bytes.TrimSpace(req.JSONSchema)) > 0 {
		taskName := strings.TrimSpace(req.TaskName)
		if taskName == "" {
			taskName = "structured_output"
		}
		bodyReq.ResponseFormat = &responseFormat{
			Type: "json_schema",
			JSONSchema: jsonSchemaFormat{
				Name:   taskName,
				Strict: true,
				Schema: req.JSONSchema,
			},
		}
	}

	reqBytes, err := json.Marshal(bodyReq)
	if err != nil {
		return Response{}, fmt.Errorf("marshal openai_compat request: %w", err)
	}

	endpoint := g.baseURL + "/chat/completions"
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(reqBytes))
	if err != nil {
		return Response{}, fmt.Errorf("build openai_compat request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if apiKey := g.resolveAPIKey(); apiKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := g.httpClient.Do(httpReq)
	if err != nil {
		return Response{}, fmt.Errorf("call openai_compat %s: %w", endpoint, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, maxOpenAIResponseBytes))
	if err != nil {
		return Response{}, fmt.Errorf("read openai_compat response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		snippet := strings.TrimSpace(string(respBytes))
		if len(snippet) > 1024 {
			snippet = snippet[:1024] + "...(truncated)"
		}
		return Response{}, fmt.Errorf("openai_compat returned HTTP %d: %s", resp.StatusCode, snippet)
	}

	var parsed chatCompletionResponse
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return Response{}, fmt.Errorf("decode openai_compat response: %w", err)
	}
	if len(parsed.Choices) == 0 {
		return Response{}, fmt.Errorf("openai_compat response had zero choices")
	}

	content := bytes.TrimSpace([]byte(parsed.Choices[0].Message.Content))
	if len(content) == 0 || !json.Valid(content) || content[0] != '{' {
		return Response{}, fmt.Errorf("openai_compat choice content is not a valid JSON object")
	}

	modelID := strings.TrimSpace(parsed.Model)
	if modelID == "" {
		modelID = g.model
	}
	return Response{
		RawJSON:      content,
		ModelID:      modelID,
		InputTokens:  parsed.Usage.PromptTokens,
		OutputTokens: parsed.Usage.CompletionTokens,
	}, nil
}

func (g *OpenAICompatGenerator) resolveAPIKey() string {
	if g.apiKeyEnv != "" {
		if v := strings.TrimSpace(os.Getenv(g.apiKeyEnv)); v != "" {
			return v
		}
	}
	if g.keyFile != "" {
		if data, err := os.ReadFile(g.keyFile); err == nil {
			if v := strings.TrimSpace(string(data)); v != "" {
				return v
			}
		}
	}
	return ""
}
