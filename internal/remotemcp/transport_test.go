package remotemcp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func bearer(token string) map[string]string {
	return map[string]string{"Authorization": "Bearer " + token}
}

func (f *fixture) initialize(t *testing.T, token, version string) string {
	t.Helper()
	w := f.request(t, "POST", "/mcp", fmt.Sprintf(`{"jsonrpc":"2.0","id":9007199254740993,"method":"initialize","params":{"protocolVersion":%q}}`, version), bearer(token), 200)
	if version == "future" {
		version = protocols[0]
	}
	if !strings.Contains(w.Body.String(), `"protocolVersion":"`+version+`"`) || !strings.Contains(w.Body.String(), `"id":9007199254740993`) ||
		len(w.Header().Get(sessionHeader)) < 40 {
		t.Fatal("initialization or session negotiation failed")
	}
	return w.Header().Get(sessionHeader)
}

func TestMCPTransportAndTools(t *testing.T) {
	f := setup(t)
	for _, method := range []string{"GET", "POST", "DELETE"} {
		w := f.request(t, method, "/mcp", "", nil, 401)
		if w.Header().Get("WWW-Authenticate") != `Bearer resource_metadata="`+issuer+`/.well-known/oauth-protected-resource"` {
			t.Fatal("invalid challenge")
		}
	}
	c := f.registerClient(t, "none")
	first := f.authorize(t, c, "work")
	second := f.authorize(t, c, "life")
	var id string
	for _, version := range []string{"2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25", "future"} {
		id = f.initialize(t, first.Access, version)
	}
	if pre := f.request(t, "OPTIONS", "/mcp", "", map[string]string{"Origin": "https://gemini.google.com"}, 204); pre.Header().Get("Access-Control-Allow-Origin") != "*" || !strings.Contains(pre.Header().Get("Access-Control-Allow-Headers"), "Mcp-Protocol-Version") {
		t.Fatal("missing CORS preflight headers")
	}
	f.request(t, "OPTIONS", "/mcp", "", map[string]string{"Origin": "http://insecure.example"}, 403)
	if consent := f.request(t, "GET", "/oauth/authorize?"+authorizeQuery(c).Encode(), "", nil, 200); consent.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("consent endpoint must not expose CORS")
	}
	h := bearer(first.Access)
	const ping = `{"jsonrpc":"2.0","id":1,"method":"ping"}`
	f.request(t, "POST", "/mcp", ping, h, 200)
	for _, badOrigin := range []string{"http://insecure.example", "null", "https://gemini.google.com/path"} {
		h["Origin"] = badOrigin
		f.request(t, "POST", "/mcp", ping, h, 403)
	}
	h["Origin"] = "https://gemini.google.com"
	h["MCP-Protocol-Version"] = "2025-11-25"
	f.request(t, "POST", "/mcp", ping, h, 200)
	h["Origin"] = issuer
	h["MCP-Protocol-Version"] = "unknown"
	f.request(t, "POST", "/mcp", ping, h, 400)
	h["MCP-Protocol-Version"] = "2025-06-18"
	h[sessionHeader] = id
	for _, method := range []string{"GET", "POST", "DELETE"} {
		other := bearer(second.Access)
		other[sessionHeader] = id
		f.request(t, method, "/mcp", ping, other, 404)
	}
	if w := f.request(t, "POST", "/mcp", `{"jsonrpc":"2.0","method":"notifications/initialized"}`, h, 202); w.Body.Len() != 0 {
		t.Fatal("notification returned a body")
	}
	var list struct {
		Result struct {
			Tools []struct {
				Name        string
				Annotations map[string]bool
			}
		}
	}
	w := f.request(t, "POST", "/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, h, 200)
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || len(list.Result.Tools) != 2 {
		t.Fatal(err)
	}
	for i, tool := range list.Result.Tools {
		if tool.Name != []string{"h8s_open", "h8s_recall"}[i] || !tool.Annotations["readOnlyHint"] ||
			tool.Annotations["destructiveHint"] || tool.Annotations["openWorldHint"] || len(tool.Annotations) != 3 {
			t.Fatal(tool)
		}
	}
	for _, method := range []string{`"method":"tools/call","params":{"name":"h8s_record"}`, `"method":"resources/list"`} {
		w := f.request(t, "POST", "/mcp", `{"jsonrpc":"2.0","id":3,`+method+`}`, h, 200)
		if !strings.Contains(w.Body.String(), `"error"`) {
			t.Fatal(w.Body.String())
		}
	}
	updated := f.exchange(t, c, map[string][]string{"grant_type": {"refresh_token"}, "refresh_token": {first.Refresh}}, 200)
	f.request(t, "POST", "/mcp", ping, h, 401)
	h["Authorization"] = "Bearer " + updated.Access
	f.request(t, "POST", "/mcp", ping, h, 200)
	f.request(t, "DELETE", "/mcp", "", h, 204)
	f.request(t, "POST", "/mcp", ping, h, 404)
}

func TestSessionCapacityAndIdleExpiry(t *testing.T) {
	ss := sessions{items: make(map[string]*session)}
	id := ss.create("first")
	done, ok := ss.use(id, "first", false)
	if !ok {
		t.Fatal("missing session")
	}
	ss.items[id].last = time.Now().Add(-time.Minute)
	for range maxSessions {
		ss.create("other")
	}
	if len(ss.items) != maxSessions {
		t.Fatal(len(ss.items))
	}
	select {
	case <-done:
	default:
		t.Fatal("oldest stream not closed")
	}
	id = ss.create("first")
	ss.items[id].last = time.Now().Add(-sessionIdle)
	if _, ok := ss.use(id, "first", false); ok {
		t.Fatal("expired session accepted")
	}
}

func TestEventStreamFlushDisconnectAndDelete(t *testing.T) {
	f := setup(t)
	token := f.authorize(t, f.registerClient(t, "none"), "work").Access
	id := f.initialize(t, token, protocols[0])
	srv := httptest.NewServer(f.server)
	defer srv.Close()
	client := srv.Client()
	client.Timeout = 3 * time.Second
	start := func(ctx context.Context) *http.Response {
		t.Helper()
		r, err := http.NewRequestWithContext(ctx, "GET", srv.URL+"/mcp", nil)
		if err != nil {
			t.Fatal(err)
		}
		r.Header.Set("Accept", "text/event-stream")
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set(sessionHeader, id)
		res, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		if res.StatusCode != 200 || res.Header.Get("Content-Type") != "text/event-stream" {
			t.Fatal(res.Status)
		}
		return res
	}
	ctx, cancel := context.WithCancel(t.Context())
	first := start(ctx)
	cancel()
	first.Body.Close()
	res := start(t.Context())
	defer res.Body.Close()
	reader := bufio.NewReader(res.Body)
	if line, err := reader.ReadString('\n'); err != nil || !strings.HasPrefix(line, ":") {
		t.Fatal("no keepalive", err)
	}
	h := bearer(token)
	h[sessionHeader] = id
	f.request(t, "DELETE", "/mcp", "", h, 204)
	if _, err := io.ReadAll(reader); err != nil {
		t.Fatal("DELETE failed to end stream", err)
	}
}

func TestCachedBootstrapIsStaticAndShared(t *testing.T) {
	f := setup(t)
	headers := bearer(f.authorize(t, f.registerClient(t, "none"), "all").Access)
	headers["MCP-Protocol-Version"] = "2025-11-25"
	metadata := func() (string, string) {
		init := f.request(t, "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25"}}`, headers, 200)
		list := f.request(t, "POST", "/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`, headers, 200)
		return init.Body.String(), list.Body.String()
	}
	init, list := metadata() // No snapshot exists yet.
	var handshake struct{ Result struct{ Instructions string } }
	var catalog struct {
		Result struct {
			Tools []struct {
				Name, Description string
				InputSchema       struct {
					Properties map[string]struct {
						Type string
						Enum []string
					}
				}
			}
		}
	}
	if err := json.Unmarshal([]byte(init), &handshake); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(list), &catalog); err != nil {
		t.Fatal(err)
	}
	instructions := handshake.Result.Instructions
	if len(instructions) >= 400 {
		t.Fatal(instructions)
	}
	for _, word := range []string{"first turn", "new conversation", "does not already contain <spine_context>", "silently call h8s_open before replying", "Do not mention"} {
		if !strings.Contains(instructions, word) {
			t.Errorf("missing %q in %s", word, instructions)
		}
	}
	open := catalog.Result.Tools[0]
	props := open.InputSchema.Properties
	if open.Name != "h8s_open" || !strings.HasPrefix(open.Description, instructions) || strings.Join(props["tier"].Enum, ",") != "full,static,delta" || props["include_static"].Type != "boolean" {
		t.Fatal(open)
	}
	f.publish(t, snapshot(t, 73))
	if nextInit, nextList := metadata(); nextInit != init || nextList != list {
		t.Fatal("snapshot changed cached MCP metadata")
	}
}
