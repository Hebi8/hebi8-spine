package remotemcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func mockH8C(t *testing.T, handle http.HandlerFunc) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "control.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "" {
			t.Error("expected a read-only GET without OAuth credentials")
		}
		handle.ServeHTTP(w, r)
	})}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	return path
}

func (f *fixture) h8cCall(t *testing.T, token, name, args string) json.RawMessage {
	t.Helper()
	type response struct {
		Result struct {
			IsError           bool
			Content           []struct{ Type, Text string }
			StructuredContent json.RawMessage
		}
	}
	w := f.request(t, "POST", "/mcp", toolBody(name, args), bearer(token), 200)
	res := decode[response](t, w).Result
	if res.IsError || len(res.Content) != 1 || res.Content[0].Type != "text" ||
		res.Content[0].Text != string(res.StructuredContent) || len(res.StructuredContent) > h8cMaxResultBytes {
		t.Fatalf("%s: unexpected result %.300s", name, w.Body.String())
	}
	return res.StructuredContent
}

func TestH8CGrantIsolation(t *testing.T) {
	fields := map[string]string{
		"h8c_sessions": "after agent limit node project query since text",
		"h8c_search":   "agent by_session errors failed file kind limit node op project query since terms tool until",
		"h8c_show":     "after after_count all around before following key limit node ref rev",
	}
	sock := mockH8C(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("metadata or denied call reached h8c")
	})
	for _, path := range []string{"", sock} {
		f := setupWithH8C(t, path)
		c := f.registerClient(t, "none")
		consent := f.request(t, "GET", "/oauth/authorize?"+authorizeQuery(c).Encode(), "", nil, 200)
		if strings.Contains(consent.Body.String(), "raw h8c transcripts") != (path != "") {
			t.Fatal("consent does not reflect transcript access")
		}
		// List again with a restricted grant after a full grant to catch
		// accidental mutation of the shared catalog.
		for _, domain := range []string{"work", "all", "life"} {
			token := f.authorize(t, c, domain).Access
			h := bearer(token)
			h[sessionHeader] = f.initialize(t, token, protocols[0])
			w := f.request(t, "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, h, 200)
			var catalog struct {
				Result struct {
					Tools []struct {
						Name        string
						Annotations map[string]bool
						InputSchema struct {
							Type                 string
							AdditionalProperties *bool
							Properties           map[string]struct{ Type string }
						}
					}
				}
			}
			if err := json.Unmarshal(w.Body.Bytes(), &catalog); err != nil {
				t.Fatal(err)
			}
			exposed := path != "" && domain == "all"
			want := []string{"h8s_open", "h8s_recall"}
			rawTools := []string{"h8c_sessions", "h8c_search", "h8c_show"}
			if exposed {
				want = append(want, rawTools...)
			}
			var names []string
			for _, tool := range catalog.Result.Tools {
				names = append(names, tool.Name)
				if !maps.Equal(tool.Annotations, map[string]bool{"readOnlyHint": true, "destructiveHint": false, "openWorldHint": false}) {
					t.Fatal(tool.Name, tool.Annotations)
				}
				if strings.HasPrefix(tool.Name, "h8c_") {
					schema := tool.InputSchema
					if got := strings.Join(slices.Sorted(maps.Keys(schema.Properties)), " "); got != fields[tool.Name] {
						t.Fatal(tool.Name, got)
					}
					if schema.Type != "object" || schema.AdditionalProperties == nil || *schema.AdditionalProperties ||
						schema.Properties["limit"].Type != "integer" || schema.Properties["node"].Type != "string" {
						t.Fatal(tool.Name, schema)
					}
				}
			}
			if !slices.Equal(names, want) || strings.Contains(w.Body.String(), sock) {
				t.Fatal(domain, names)
			}
			for _, name := range append(rawTools, "h8c_forget") {
				if exposed && name != "h8c_forget" {
					continue
				}
				args := `{}`
				if name == "h8c_show" {
					args = `{"ref":"desk/cli:a","all":true}`
				}
				if domain == "life" {
					args = `{"domain":"all"}`
				}
				w := f.request(t, "POST", "/mcp", toolBody(name, args), h, 200)
				if path == "" || name == "h8c_forget" {
					if !strings.Contains(w.Body.String(), `"code":-32602`) {
						t.Fatal("disabled or unknown tool accepted", w.Body.String())
					}
				} else if !strings.Contains(w.Body.String(), `"isError":true`) || !strings.Contains(w.Body.String(), `"text":"domain not authorized"`) {
					t.Fatal(domain, name, w.Body.String())
				}
			}
		}
	}
}

func TestH8CControlRoutes(t *testing.T) {
	requests := make(chan *url.URL, 1)
	f := setupWithH8C(t, mockH8C(t, func(w http.ResponseWriter, r *http.Request) {
		requests <- r.URL
		switch r.URL.Path {
		case "/v1/sessions":
			io.WriteString(w, `{"nodes":[{"name":"desk"}],"sessions":[{"ref":"desk/cli:sample","title":"route A"}],"next":"cursor+2"}`)
		case "/v1/sessions/search":
			if r.URL.Query().Get("by_session") == "true" {
				io.WriteString(w, `{"nodes":[],"hits":[],"sessions":[{"ref":"desk/cli:sample","first":1,"last":7,"hits":3}],"more":false}`)
			} else {
				io.WriteString(w, `{"nodes":[{"searched":"live","partial":true}],"hits":[{"ref":"desk/cli:sample","id":7,"rev":9007199254740993,"snippet":"route A"}],"more":true}`)
			}
		case "/v1/sessions/messages":
			io.WriteString(w, `{"session":{"ref":"desk/cli:sample"},"messages":[
				{"id":6,"seq":2,"kind":"meta","text":"system marker"},
				{"id":7,"seq":3,"role":"assistant","text":"route A","thinking":"verify","calls":[{"tool":"read","input":"file.go","output":"done"}],"usage":{"input":5}}
			],"rev":9007199254740993,"moved":true,"next":7,"from":"cache","stale":true}`)
		default:
			http.NotFound(w, r)
		}
	}))
	token := f.authorize(t, f.registerClient(t, "none"), "all").Access
	day := time.Date(2026, 10, 1, 0, 0, 0, 0, time.Local)
	for _, tc := range []struct {
		name, args, path string
		want             url.Values
		fragments        []string
	}{
		{"h8c_sessions", `{"node":"desk","agent":"cli","project":"a&b","query":"route A","text":["b","c+"],"since":"2026-10-01T00:00:00Z","after":"cur+/=&","limit":5}`, "/v1/sessions",
			url.Values{"node": {"desk"}, "agent": {"cli"}, "project": {"a&b"}, "text": {"route A", "b", "c+"}, "since": {"1790812800000"}, "after": {"cur+/=&"}, "limit": {"5"}},
			[]string{`"next":"cursor+2"`, `"ref":"desk/cli:sample"`}},
		{"h8c_search", `{"node":"desk","agent":"cli","project":"proj","query":"route A","terms":["b","c"],"file":"src/file.go","op":"change","failed":true,"tool":"edit","kind":"text","errors":true,"since":"2026-10-01","until":"2026-10-01","limit":3}`, "/v1/sessions/search",
			url.Values{"node": {"desk"}, "agent": {"cli"}, "project": {"proj"}, "q": {"route A", "b", "c"}, "file": {"src/file.go"}, "op": {"change"}, "failed": {"true"}, "tool": {"edit"}, "kind": {"text"}, "error": {"true"},
				"since": {strconv.FormatInt(day.UnixMilli(), 10)}, "until": {strconv.FormatInt(day.AddDate(0, 0, 1).UnixMilli()-1, 10)}, "limit": {"3"}},
			[]string{`"partial":true`, `"id":7`, `"rev":9007199254740993`, `"more":true`}},
		{"h8c_search", `{"by_session":true,"limit":101}`, "/v1/sessions/search",
			url.Values{"by_session": {"true"}, "limit": {"100"}}, []string{`"hits":3`, `"first":1`, `"last":7`}},
		{"h8c_show", `{"ref":"desk/cli:sample","after":5,"limit":2}`, "/v1/sessions/messages",
			url.Values{"node": {"desk"}, "key": {"cli:sample"}, "after": {"5"}, "limit": {"2"}},
			[]string{`"thinking":"verify"`, `"output":"done"`, `"usage":{"input":5}`, `"next":7`, `"stale":true`}},
		{"h8c_show", `{"node":"desk","key":"cli:sample","around":7,"before":0,"after_count":0,"rev":9007199254740993}`, "/v1/sessions/messages",
			url.Values{"node": {"desk"}, "key": {"cli:sample"}, "around": {"7"}, "before": {"0"}, "after": {"0"}, "rev": {"9007199254740993"}},
			[]string{`"moved":true`, `"rev":9007199254740993`}},
		{"h8c_show", `{"ref":"cli:sample","around":7,"all":true}`, "/v1/sessions/messages",
			url.Values{"key": {"cli:sample"}, "around": {"7"}, "before": {"8"}, "after": {"2"}}, []string{`"kind":"meta"`}},
		{"h8c_show", `{"ref":"desk/cli:sample","around":7,"following":4,"rev":0}`, "/v1/sessions/messages",
			url.Values{"node": {"desk"}, "key": {"cli:sample"}, "around": {"7"}, "before": {"8"}, "after": {"4"}, "rev": {"0"}}, nil},
		{"h8c_show", `{"ref":"cli:sample","around":7,"after":3}`, "/v1/sessions/messages",
			url.Values{"key": {"cli:sample"}, "around": {"7"}, "before": {"8"}, "after": {"3"}}, nil},
		{"h8c_show", `{"ref":"h8c://desk/cli:sample@r9#id7","before":1,"after_count":1}`, "/v1/sessions/messages",
			url.Values{"node": {"desk"}, "key": {"cli:sample"}, "around": {"7"}, "before": {"1"}, "after": {"1"}, "rev": {"9"}}, nil},
		{"h8c_show", `{"ref":"h8c://desk/cli:sample#id7"}`, "/v1/sessions/messages",
			url.Values{"node": {"desk"}, "key": {"cli:sample"}, "around": {"7"}, "before": {"8"}, "after": {"2"}}, nil},
		{"h8c_show", `{"ref":"cli:sample","limit":0}`, "/v1/sessions/messages",
			url.Values{"key": {"cli:sample"}, "after": {"0"}, "limit": {"20"}}, nil},
	} {
		res := f.h8cCall(t, token, tc.name, tc.args)
		u := <-requests
		if u.Path != tc.path || u.RawQuery != tc.want.Encode() {
			t.Fatalf("%s: got %s, want %s?%s", tc.args, u, tc.path, tc.want.Encode())
		}
		for _, fragment := range tc.fragments {
			if !bytes.Contains(res, []byte(fragment)) {
				t.Fatalf("%s: missing %s in %s", tc.name, fragment, res)
			}
		}
		if !strings.Contains(tc.args, `"all":true`) && bytes.Contains(res, []byte("system marker")) {
			t.Fatal("meta message visible by default")
		}
	}
}

func TestH8CWhen(t *testing.T) {
	loc := time.FixedZone("test", -5*3600)
	now := time.Date(2026, 10, 2, 1, 0, 0, 0, loc)
	for value, want := range map[string]int64{
		"0": now.UnixMilli(), "0d": now.UnixMilli(),
		"36h": now.Add(-36 * time.Hour).UnixMilli(), "7d": now.AddDate(0, 0, -7).UnixMilli(),
		"2026-10-01":    time.Date(2026, 10, 1, 0, 0, 0, 0, loc).UnixMilli(),
		"1790812800123": 1790812800123, "2026-10-01T01:00:00.123+01:00": 1790812800123,
	} {
		if got, err := h8cWhen(value, now, false); err != nil || got != want {
			t.Errorf("%q: got %d, %v, want %d", value, got, err, want)
		}
	}
}

func TestH8CInvalidArguments(t *testing.T) {
	f := setupWithH8C(t, mockH8C(t, func(w http.ResponseWriter, r *http.Request) {
		t.Error("invalid arguments reached the socket", r.URL)
	}))
	token := f.authorize(t, f.registerClient(t, "none"), "all").Access
	for name, inputs := range map[string][]string{
		"h8c_sessions": {`[]`, `null`, `{"after":5}`, `{"text":"word"}`, `{"limit":-1}`, `{"since":"yesterday"}`, `{"since":"-1h"}`,
			`{"node":null}`, `{"text":[null]}`, `{"Node":"desk"}`},
		"h8c_search": {`{"path":"other"}`, `{"op":"write"}`, `{"since":"2","until":"1"}`, `{"until":"soon"}`, `{"terms":[""]}`, `{"errors":"true"}`,
			`{"errors":null}`, `{"terms":null}`, `{"terms":["OK",null]}`, `{"query":"a","query":"b"}`,
			fmt.Sprintf(`{"query":%q}`, strings.Repeat("a", 4097))},
		"h8c_show": {`{}`, `{"key":"cli:a"}`, `{"ref":"desk/"}`, `{"ref":"/cli:a"}`,
			`{"ref":"cli:a","around":null}`, `{"ref":"h8c://desk/cli:a@t123"}`, `{"ref":"h8c://desk/cli:a#id5","around":6}`,
			`{"ref":"h8c://desk/cli:a@r7#id5","rev":8}`, `{"ref":"h8c://desk/cli:a#id999999999999999999999999999"}`,
			`{"ref":"cli:a","node":"desk"}`, `{"ref":"cli:a","after":-1}`, `{"ref":"cli:a","rev":1}`,
			`{"ref":"cli:a","before":1}`, `{"ref":"cli:a","after_count":1}`, `{"ref":"cli:a","around":0}`,
			`{"ref":"cli:a","around":1,"after":2,"after_count":3}`, `{"ref":"cli:a","around":1,"after_count":2,"following":4}`,
			`{"ref":"cli:a","around":3,"before":98,"after_count":2}`, `{"ref":"cli:a","around":3,"rev":-1}`},
	} {
		for _, args := range inputs {
			w := f.request(t, "POST", "/mcp", toolBody(name, args), bearer(token), 200)
			if !strings.Contains(w.Body.String(), `"isError":true`) {
				t.Errorf("%s accepted %.80s", name, args)
			}
		}
	}
}

func TestH8CShowBudgets(t *testing.T) {
	long := strings.Repeat("\u20ac", 3000)
	call := map[string]any{"tool": "read", "input": long, "output": long}
	f := setupWithH8C(t, mockH8C(t, func(w http.ResponseWriter, r *http.Request) {
		var messages []any
		for i := 1; i <= 12; i++ {
			messages = append(messages, map[string]any{
				"id": i * 10, "role": "assistant", "text": long, "thinking": long,
				"calls": []any{call, call, call, call, call}, "calls_dropped": 2,
			})
		}
		respond(w, 200, map[string]any{"messages": messages, "next": 0, "has_before": false, "rev": 5})
	}))
	token := f.authorize(t, f.registerClient(t, "none"), "all").Access
	for _, tc := range []struct {
		args   string
		anchor int64
	}{
		{`{"ref":"desk/cli:sample"}`, 10},
		{`{"ref":"desk/cli:sample","around":70,"before":6,"after_count":5}`, 70},
		{`{"ref":"desk/cli:sample","around":120,"before":11}`, 120},
		{`{"ref":"h8c://desk/cli:sample#id110","before":10}`, 110},
	} {
		raw := f.h8cCall(t, token, "h8c_show", tc.args)
		var page struct {
			Messages  []h8cMessage
			Next      int64
			HasBefore bool `json:"has_before"`
		}
		if err := json.Unmarshal(raw, &page); err != nil || len(page.Messages) == 0 || len(page.Messages) >= 12 {
			t.Fatal("expected a bounded page", err)
		}
		first, last := page.Messages[0].ID, page.Messages[len(page.Messages)-1].ID
		if first > tc.anchor || last < tc.anchor || page.HasBefore != (first > 10) ||
			last == 120 && page.Next != 0 || last < 120 && page.Next != last {
			t.Fatal(tc.args, first, last, page.HasBefore, page.Next)
		}
		for i, m := range page.Messages {
			if m.ID != first+int64(i)*10 || !m.Truncated || len(m.Text) > 4096 || len(m.Thinking) > 2048 || len(m.Calls) != 4 || m.CallsDropped != 3 {
				t.Fatal("inconsistent message window or truncation", m.ID)
			}
			c := m.Calls[0]
			if !c.Truncated || len(c.Input) > 1024 || len(c.Output) > 1024 {
				t.Fatal("tool calls exceeded the budget")
			}
			for _, s := range []string{m.Text, m.Thinking, c.Input, c.Output} {
				if s == "" || !strings.HasPrefix(long, s) {
					t.Fatal("clipped within a UTF-8 sequence")
				}
			}
		}
	}
}

func TestH8CFileLists(t *testing.T) {
	files := make([]string, 500)
	for i := range files {
		files[i] = fmt.Sprintf("src/%s/%d.go", strings.Repeat("deep/", 24), i)
	}
	entry := map[string]any{"ref": "desk/cli:a", "files": files}
	f := setupWithH8C(t, mockH8C(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/sessions":
			respond(w, 200, map[string]any{"sessions": []any{entry}, "next": "cursor+2"})
		case "/v1/sessions/messages":
			var changed []map[string]string
			for _, path := range files[:100] {
				changed = append(changed, map[string]string{"path": path, "op": "change"})
			}
			call := map[string]any{"tool": "edit", "files": changed}
			msg := map[string]any{"id": 5, "role": "assistant", "text": "anchor", "calls": []any{call, call, call, call, call}}
			respond(w, 200, map[string]any{"session": entry, "messages": []any{msg}})
		}
	}))
	token := f.authorize(t, f.registerClient(t, "none"), "all").Access
	list := string(f.h8cCall(t, token, "h8c_sessions", "{}"))
	if !strings.Contains(list, `"files_omitted":true`) || !strings.Contains(list, `"next":"cursor+2"`) {
		t.Fatal("lost a pagination cursor while trimming file lists")
	}
	page := string(f.h8cCall(t, token, "h8c_show", `{"ref":"desk/cli:a","around":5}`))
	if !strings.Contains(page, `"files_omitted":true`) || strings.Count(page, `"truncated":true`) != 5 || !strings.Contains(page, `"text":"anchor"`) {
		t.Fatal("lost the anchor or short tool calls while trimming file lists")
	}
}

func TestH8CErrors(t *testing.T) {
	f := setupWithH8C(t, mockH8C(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("project") {
		case "redirect":
			http.Redirect(w, r, "/v1/sessions/export", http.StatusFound)
		case "missing":
			http.Error(w, "private upstream diagnostic", http.StatusNotFound)
		case "broken":
			io.WriteString(w, `{"sessions":`)
		case "shape":
			io.WriteString(w, `{"sessions":{}}`)
		case "short":
			w.Header().Set("Content-Length", "1000")
			io.WriteString(w, `{"sessions":[]}`)
		case "large":
			fmt.Fprintf(w, `{"sessions":[{"title":%q}]}`, strings.Repeat("x", h8cMaxResultBytes))
		case "oversize":
			io.WriteString(w, `{"sessions":[]}`+strings.Repeat(" ", h8cMaxResponseBytes))
		case "slow":
			<-r.Context().Done()
		default:
			t.Error("unexpected h8c request", r.URL)
		}
	}))
	token := f.authorize(t, f.registerClient(t, "none"), "all").Access
	for project, want := range map[string]string{
		"redirect": "HTTP 302", "missing": "HTTP 404", "broken": "invalid h8c response",
		"large": "too large", "oversize": "too large", "shape": "invalid h8c response", "short": "h8c unavailable",
	} {
		w := f.request(t, "POST", "/mcp", toolBody("h8c_sessions", fmt.Sprintf(`{"project":%q}`, project)), bearer(token), 200)
		if got := w.Body.String(); !strings.Contains(got, `"isError":true`) || !strings.Contains(got, want) || strings.Contains(got, "private") {
			t.Fatal(project, got)
		}
	}
	if timeout := f.h8c.Timeout; timeout <= 0 || timeout >= 30*time.Second {
		t.Fatal("unbounded h8c call", timeout)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if _, err := f.call(ctx, "all", "h8c_sessions", json.RawMessage(`{"project":"slow"}`)); err != h8cUnavailable {
		t.Fatal("socket did not respect caller deadline", err)
	}
}

func TestH8CUnavailable(t *testing.T) {
	f := setupWithH8C(t, filepath.Join(t.TempDir(), "missing.sock"))
	f.publish(t, snapshot(t, 71))
	h := bearer(f.authorize(t, f.registerClient(t, "none"), "all").Access)
	for _, name := range []string{"h8c_sessions", "h8c_search", "h8c_show"} {
		args := `{}`
		if name == "h8c_show" {
			args = `{"ref":"desk/cli:a"}`
		}
		w := f.request(t, "POST", "/mcp", toolBody(name, args), h, 200)
		if got := w.Body.String(); !strings.Contains(got, `"isError":true`) || !strings.Contains(got, `"text":"h8c unavailable"`) || strings.Contains(got, "missing.sock") {
			t.Fatal(name, got)
		}
	}
	f.request(t, "GET", "/healthz", "", nil, 200)
	for _, name := range []string{"h8s_open", "h8s_recall"} {
		w := f.request(t, "POST", "/mcp", toolBody(name, `{}`), h, 200)
		if !strings.Contains(w.Body.String(), `"isError":false`) {
			t.Fatal(name, w.Body.String())
		}
	}
}
