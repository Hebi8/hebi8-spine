package llm_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hebi8/hebi8-spine/internal/config"
	"github.com/Hebi8/hebi8-spine/internal/llm"
)

func TestExecGeneratorEnvSentinelFormatsAndErrors(t *testing.T) {
	tmp := t.TempDir()
	// Make sure parent env H8S_MODE=interactive gets overridden to H8S_MODE=off!
	t.Setenv("H8S_MODE", "interactive")

	// 1. Direct JSON business output + assert H8S_MODE=off + assert sentinel on system & prompt
	directScript := filepath.Join(tmp, "direct.sh")
	scriptBody := `#!/bin/sh
if [ "$H8S_MODE" != "off" ]; then
  echo "expected H8S_MODE=off, got $H8S_MODE" >&2
  exit 2
fi
cat > "` + filepath.Join(tmp, "captured-req.json") + `"
printf '{"notes":[],"rule_updates":[],"marks":[]}\n'
`
	if err := os.WriteFile(directScript, []byte(scriptBody), 0o700); err != nil {
		t.Fatal(err)
	}

	gen, err := llm.NewExecGenerator(config.LLMConfig{
		Driver:     "exec",
		Command:    []string{directScript},
		Model:      "wrapper-model",
		TimeoutSec: 10,
	})
	if err != nil {
		t.Fatal(err)
	}

	resp, err := gen.GenerateJSON(context.Background(), llm.Request{
		TaskName:   "extract_episode",
		System:     "Do NOT inspect files or run shell commands.",
		Prompt:     "Summarize episode",
		JSONSchema: json.RawMessage(`{"type":"object"}`),
	})
	if err != nil {
		t.Fatalf("exec direct GenerateJSON: %v", err)
	}
	if resp.ModelID != "wrapper-model" || string(resp.RawJSON) != `{"notes":[],"rule_updates":[],"marks":[]}` {
		t.Fatalf("unexpected direct response: %+v", resp)
	}

	capturedBytes, err := os.ReadFile(filepath.Join(tmp, "captured-req.json"))
	if err != nil {
		t.Fatal(err)
	}
	var captured llm.Request
	if err := json.Unmarshal(capturedBytes, &captured); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(captured.System, llm.CompilerInternalSentinel+"\n") {
		t.Fatalf("system missing first-line sentinel: %q", captured.System)
	}
	if !strings.HasPrefix(captured.Prompt, llm.CompilerInternalSentinel+"\n") {
		t.Fatalf("prompt missing first-line sentinel: %q", captured.Prompt)
	}

	// 2. Wrapper JSON response format
	wrapScript := filepath.Join(tmp, "wrap.sh")
	wrapBody := `#!/bin/sh
cat >/dev/null
printf '{"raw_json":{"nodes":[{"summary_text":"完成测试"}]},"model_id":"custom-exec-v1","input_tokens":120,"output_tokens":45}\n'
`
	if err := os.WriteFile(wrapScript, []byte(wrapBody), 0o700); err != nil {
		t.Fatal(err)
	}
	wrapGen, err := llm.NewExecGenerator(config.LLMConfig{Driver: "exec", Command: []string{wrapScript}})
	if err != nil {
		t.Fatal(err)
	}
	wResp, err := wrapGen.GenerateJSON(context.Background(), llm.Request{TaskName: "fold_trunk", System: "s", Prompt: "p"})
	if err != nil {
		t.Fatalf("exec wrapper GenerateJSON: %v", err)
	}
	if wResp.ModelID != "custom-exec-v1" || wResp.InputTokens != 120 || wResp.OutputTokens != 45 || !strings.Contains(string(wResp.RawJSON), "完成测试") {
		t.Fatalf("unexpected wrapper response: %+v", wResp)
	}

	// 3. Non-zero exit includes stderr
	failScript := filepath.Join(tmp, "fail.sh")
	if err := os.WriteFile(failScript, []byte("#!/bin/sh\necho 'quota exceeded stderr' >&2\nexit 7\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	failGen, _ := llm.NewExecGenerator(config.LLMConfig{Driver: "exec", Command: []string{failScript}})
	if _, err := failGen.GenerateJSON(context.Background(), llm.Request{TaskName: "extract_episode"}); err == nil || !strings.Contains(err.Error(), "quota exceeded stderr") {
		t.Fatalf("expected stderr in error, got: %v", err)
	}

	// 4. Timeout enforcement
	slowScript := filepath.Join(tmp, "slow.sh")
	if err := os.WriteFile(slowScript, []byte("#!/bin/sh\nexec sleep 5\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	slowGen, _ := llm.NewExecGenerator(config.LLMConfig{Driver: "exec", Command: []string{slowScript}, TimeoutSec: 1})
	if _, err := slowGen.GenerateJSON(context.Background(), llm.Request{TaskName: "extract_episode"}); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("expected timeout error, got: %v", err)
	}
}

func TestOpenAICompatGeneratorStrictSchemaAndKeyFallback(t *testing.T) {
	base := t.TempDir()
	paths := config.Paths{
		ConfigDir: filepath.Join(base, "config"),
		DataDir:   filepath.Join(base, "data"),
		CacheDir:  filepath.Join(base, "cache"),
	}
	if err := paths.EnsureDirs(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.LLMKeyFile(), []byte("file-fallback-key-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TEST_H8S_API_KEY", "")

	var gotAuth string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "test-model-actual",
			"choices": []map[string]any{
				{"message": map[string]any{"content": `{"notes":[],"rule_updates":[],"marks":[]}`}},
			},
			"usage": map[string]any{
				"prompt_tokens":     88,
				"completion_tokens": 19,
			},
		})
	}))
	defer srv.Close()

	gen, err := llm.NewOpenAICompatGenerator(config.LLMConfig{
		Driver:     "openai_compat",
		BaseURL:    srv.URL + "/v1",
		Model:      "test-model",
		APIKeyEnv:  "TEST_H8S_API_KEY",
		TimeoutSec: 10,
	}, paths)
	if err != nil {
		t.Fatal(err)
	}

	temp := 0.1
	resp, err := gen.GenerateJSON(context.Background(), llm.Request{
		TaskName:    "extract_episode",
		System:      "Do NOT inspect files or run shell commands.",
		Prompt:      "input payload",
		JSONSchema:  json.RawMessage(`{"type":"object","properties":{"notes":{"type":"array"}}}`),
		MaxTokens:   1024,
		Temperature: &temp,
	})
	if err != nil {
		t.Fatalf("openai_compat GenerateJSON: %v", err)
	}
	if gotAuth != "Bearer file-fallback-key-123" {
		t.Fatalf("expected file fallback api key, got Authorization=%q", gotAuth)
	}
	if resp.ModelID != "test-model-actual" || resp.InputTokens != 88 || resp.OutputTokens != 19 {
		t.Fatalf("unexpected response metadata: %+v", resp)
	}

	// Verify response_format json_schema strict=true and sentinel on messages
	rf, ok := gotBody["response_format"].(map[string]any)
	if !ok || rf["type"] != "json_schema" {
		t.Fatalf("missing response_format json_schema: %+v", gotBody)
	}
	js := rf["json_schema"].(map[string]any)
	if js["name"] != "extract_episode" || js["strict"] != true {
		t.Fatalf("unexpected json_schema block: %+v", js)
	}
	msgs := gotBody["messages"].([]any)
	sysContent := msgs[0].(map[string]any)["content"].(string)
	usrContent := msgs[1].(map[string]any)["content"].(string)
	if !strings.HasPrefix(sysContent, llm.CompilerInternalSentinel+"\n") || !strings.HasPrefix(usrContent, llm.CompilerInternalSentinel+"\n") {
		t.Fatalf("missing sentinel on openai_compat messages: sys=%q usr=%q", sysContent, usrContent)
	}

	// Env var takes precedence over file key
	t.Setenv("TEST_H8S_API_KEY", "env-priority-key-999")
	if _, err := gen.GenerateJSON(context.Background(), llm.Request{TaskName: "fold_trunk", System: "s", Prompt: "p"}); err != nil {
		t.Fatal(err)
	}
	if gotAuth != "Bearer env-priority-key-999" {
		t.Fatalf("expected env api key precedence, got %q", gotAuth)
	}
}
