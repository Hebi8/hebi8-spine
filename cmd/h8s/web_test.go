package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hebi8/hebi8-spine/internal/compile"
	"github.com/Hebi8/hebi8-spine/internal/config"
)

// Exercise the actual CLI path including config reload, the h8c control socket,
// the local JSONL reader and an offline exec fixture for extraction and folding.
func TestWebToCompile(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("HEBI8XC_DIR", filepath.Join(dir, "external"))
	for _, d := range []string{"CONFIG", "DATA", "CACHE"} {
		t.Setenv("H8S_"+d+"_DIR", filepath.Join(dir, d))
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cli := func(args ...string) string {
		t.Helper()
		var out strings.Builder
		if err := run(ctx, args, nil, &out, io.Discard); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		return strings.TrimSpace(out.String())
	}
	cli("init", "--node-id", "test", "--root", "ONLY_IN_OPENING")
	paths, err := config.ResolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(paths.ConfigFile())
	if err != nil {
		t.Fatal(err)
	}
	cfg.Source.ControlSock = filepath.Join(dir, "control.sock")
	ln, err := net.Listen("unix", cfg.Source.ControlSock)
	if err != nil {
		t.Fatal(err)
	}
	upstream := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/sessions/purged":
			fmt.Fprint(w, `{"sessions":[{"node_id":"test","key":"cli:forgotten","purged":true}]}`)
		case "/v1/sessions":
			fmt.Fprint(w, `{"sessions":[{"node_id":"test","key":"cli:gone","messages":1},{"node_id":"test","key":"cli:present","messages":1}]}`)
		case "/v1/sessions/messages":
			if r.URL.Query().Get("key") == "cli:gone" {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `{"messages":[{"seq":0,"id":1,"role":"user","text":"hello"}]}`)
		}
	})}
	go upstream.Serve(ln)
	defer upstream.Close()
	cfg.LLM = config.LLMConfig{Driver: "exec", Command: []string{"sh", "-c", `
input=$(cat)
case "$input" in
  *ONLY_IN_OPENING*|*ARCHIVE_ONLY*) exit 1 ;;
  *extract_episode*author_kind=human*决定了*)
    echo '{"notes":[{"title":"Web","decision":"保留草图","status_tag":"decided","human_quote":"决定了，这次保留所有原始草图。","authority_anchor":"jsonl://gemini/primary/draft.jsonl#L1","domain":"life"}],"marks":[],"rule_updates":[]}' ;;
  *fold_trunk*) echo '{"nodes":[{"summary_text":"保留草图","anchors":[],"covered_ids":[]}]}' ;;
  *) exit 1 ;;
esac`}}
	if err := config.Save(paths.ConfigFile(), cfg); err != nil {
		t.Fatal(err)
	}
	if err := run(ctx, []string{"web", "--listen", "0.0.0.0:0"}, nil, io.Discard, io.Discard); err == nil {
		t.Fatal("non-loopback accepted")
	}
	tokenFile := filepath.Join(dir, "test.token")
	token := cli("web", "--print-token", "--token-file", tokenFile)
	pr, pw := io.Pipe()
	defer pr.Close()
	done := make(chan error, 1)
	go func() {
		err := run(ctx, []string{"web", "--listen", "127.0.0.1:0", "--token-file", tokenFile}, nil, pw, io.Discard)
		pw.CloseWithError(err)
		done <- err
	}()
	line, err := bufio.NewReader(pr).ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	address := strings.TrimSpace(strings.TrimPrefix(line, "h8s web listening on "))
	if !strings.HasPrefix(address, "http://127.0.0.1:") || strings.Contains(line, token) {
		t.Fatal("incorrect web startup")
	}
	api := func(method, path, data string) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, address+"/api/v1/"+path, strings.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Origin", "chrome-extension://aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("%s: %d %v %s", path, res.StatusCode, err, body)
		}
		return body
	}
	api("PUT", "accounts", `{"provider":"gemini","account_key":"primary","scope":"craft:ink","domain":"work","inject_mode":"auto"}`)
	api("PUT", "accounts", `{"provider":"gemini","account_key":"drawing","compile_policy":"archive_only","inject_mode":"off"}`)
	var o struct{ XML string }
	if err := json.Unmarshal(api("GET", "open?provider=gemini&account_key=primary", ""), &o); err != nil || !strings.Contains(o.XML, "ONLY_IN_OPENING") {
		t.Fatal(err, o)
	}
	for key, prompt := range map[string]string{"primary": o.XML + "\n\n请看这个例子。决定了，这次保留所有原始草图。", "drawing": "决定了，ARCHIVE_ONLY"} {
		body := fmt.Sprintf(`{"provider":"gemini","account_key":%q,"conversation_id":"draft","updated_at_ms":%d,"messages":[{"id":"u","seq":0,"role":"user","text":%q}]}`, key, time.Now().UnixMilli(), prompt)
		api("POST", "webchats/sync", body)
		api("POST", "webchats/sync", body)
		b, err := os.ReadFile(filepath.Join(paths.WebChatsDir(), "gemini", key, "draft.jsonl"))
		var line struct{ Text string }
		if err != nil || json.Unmarshal(b, &line) != nil || line.Text != prompt {
			t.Fatalf("incomplete raw archive %s", key)
		}
	}
	var result compile.Result
	if err := json.Unmarshal([]byte(cli("compile", "--ignore-quiet-window", "--json")), &result); err != nil {
		t.Fatal(err)
	}
	if result.ForgottenRedacted != 1 || result.EpisodesCompiled != 1 || result.EpisodesSkipped != 1 || result.NotesInserted != 1 || result.TrunkL0Folded != 1 {
		t.Fatalf("%+v", result)
	}
	db, err := sql.Open("sqlite", "file:"+paths.SpineDB()+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for query, want := range map[string]int{
		`SELECT count(*) FROM episodes`: 2,
		`SELECT count(*) FROM episodes WHERE source_id='h8c' AND session_key='cli:present'`:                                                                                                                                         1,
		`SELECT count(*) FROM episodes WHERE source_id='jsonl' AND session_key='jsonl:gemini/primary/draft.jsonl' AND status='compiled'`:                                                                                            1,
		`SELECT count(*) FROM event_notes WHERE domain='work' AND scope='craft:ink' AND actor_kind='human' AND status_tag='decided' AND authority_anchor='jsonl://gemini/primary/draft.jsonl#L1' AND human_quote='决定了，这次保留所有原始草图。'`: 1,
	} {
		var n int
		if err := db.QueryRow(query).Scan(&n); err != nil || n != want {
			t.Errorf("%s => %d, %v", query, n, err)
		}
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
