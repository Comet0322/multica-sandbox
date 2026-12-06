package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"sandbox-gateway/forge"
	"sandbox-gateway/mcp"
	"sandbox-gateway/policy"
)

type tasks map[string]policy.TaskFacts

func (t tasks) TaskFacts(_ context.Context, ticket string) (policy.TaskFacts, error) {
	return t[ticket], nil
}

const forgeTicket = "glpat-the-gateways-own"

// gitlab fakes the few endpoints of GitLab's API the tools call, for the
// project group/app-a, and records the merge requests opened.
type gitlab struct {
	mu     sync.Mutex
	opened []map[string]string
}

func (g *gitlab) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("PRIVATE-TOKEN") != forgeTicket {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"message":"401 Unauthorized"}`)
		return
	}
	const project = "/api/v4/projects/group%2Fapp-a"
	w.Header().Set("Content-Type", "application/json")
	mr := `{"iid":1,"title":"Fix","state":"opened","detailed_merge_status":"mergeable","source_branch":"agent/x","target_branch":"main","sha":"abc","web_url":"http://gitlab.example/group/app-a/-/merge_requests/1","head_pipeline":{"id":7,"status":"success"}}`
	switch r.Method + " " + r.URL.EscapedPath() {
	case "GET /api/v4/users": // ana and bo set their public emails
		switch r.URL.Query().Get("search") {
		case "ana@example.com":
			io.WriteString(w, `[{"id":1,"username":"ana","state":"active","public_email":"ana@example.com"}]`)
		case "bo@example.com":
			io.WriteString(w, `[{"id":2,"username":"bo","state":"active","public_email":"bo@example.com"}]`)
		default:
			io.WriteString(w, `[]`)
		}
	case "GET " + project + "/members/all/1":
		io.WriteString(w, `{"id":1,"access_level":30,"state":"active"}`)
	case "GET " + project + "/members/all/2":
		io.WriteString(w, `{"id":2,"access_level":20,"state":"active"}`)
	case "GET " + project:
		io.WriteString(w, `{"id":3,"default_branch":"main"}`)
	case "POST " + project + "/merge_requests":
		var body map[string]string
		json.NewDecoder(r.Body).Decode(&body)
		g.mu.Lock()
		defer g.mu.Unlock()
		if len(g.opened) > 0 {
			w.WriteHeader(http.StatusConflict)
			io.WriteString(w, `{"message":["Another open merge request already exists for this source branch: !1"]}`)
			return
		}
		g.opened = append(g.opened, body)
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, mr)
	case "GET " + project + "/merge_requests/1":
		io.WriteString(w, mr)
	case "GET " + project + "/merge_requests/1/pipelines":
		io.WriteString(w, `[{"id":7,"sha":"abc","status":"success"}]`)
	case "GET " + project + "/pipelines":
		if r.URL.Query().Get("ref") != "agent/x" {
			io.WriteString(w, `[]`)
			return
		}
		io.WriteString(w, `[{"id":7,"status":"success","ref":"agent/x","sha":"abc","web_url":"http://gitlab.example/group/app-a/-/pipelines/7"}]`)
	case "GET " + project + "/pipelines/7":
		io.WriteString(w, `{"id":7,"status":"success","ref":"agent/x","sha":"abc","web_url":"http://gitlab.example/group/app-a/-/pipelines/7"}`)
	case "GET " + project + "/pipelines/7/jobs":
		io.WriteString(w, `[{"id":11,"name":"test","stage":"test","status":"success"}]`)
	default:
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"message":"404 Project Not Found"}`)
	}
}

type fixture struct {
	url    string
	gitlab *gitlab
	audit  *bytes.Buffer
}

func newFixture(t *testing.T) fixture {
	gl := &gitlab{}
	glSrv := httptest.NewServer(gl)
	t.Cleanup(glSrv.Close)
	base, _ := url.Parse(glSrv.URL)
	member := &policy.Member{Email: "ana@example.com", Name: "Ana Lima"}
	live := policy.TaskFacts{State: policy.TaskLive, TaskID: "t1", IssueID: "i1", IssueKey: "ENG-12", WorkspaceSlug: "acme", ProjectID: "p1",
		Repos: []policy.Repo{policy.RepoOf("gitlab.example", "group/app-a")}, Member: member}
	ended := live
	ended.State = policy.TaskEnded
	chat := policy.TaskFacts{State: policy.TaskLive, TaskID: "t3", Member: member}
	reporter := live
	reporter.TaskID, reporter.Member = "t4", &policy.Member{Email: "bo@example.com"}
	stranger := live
	stranger.TaskID, stranger.Member = "t5", &policy.Member{Email: "cy@example.com"}
	audit := &bytes.Buffer{}
	srv := httptest.NewServer(mcp.New(mcp.Config{
		Tasks:      tasks{"mat_live": live, "mat_ended": ended, "mat_chat": chat, "mat_reporter": reporter, "mat_stranger": stranger},
		MulticaURL: "http://multica.example/",
		Forge:      forge.New(forge.Config{Base: base, Ticket: forgeTicket, CIConfigProjects: []string{"group/ci-config"}}),
		RepoHost:   "gitlab.example",
		Audit:      slog.New(slog.NewJSONHandler(audit, nil)),
		Log:        slog.New(slog.NewTextHandler(io.Discard, nil)),
	}))
	t.Cleanup(srv.Close)
	return fixture{srv.URL, gl, audit}
}

// post sends one raw message with token as the bearer.
func (f fixture) post(t *testing.T, ticket, body string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, f.url, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+ticket)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if len(b) > 0 {
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatalf("answer %q: %v", b, err)
		}
	}
	return resp.StatusCode, m
}

// callTool calls a tool and returns its text and isError.
func (f fixture) callTool(t *testing.T, ticket, name string, args any) (string, bool) {
	t.Helper()
	a, _ := json.Marshal(args)
	status, m := f.post(t, ticket, `{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"`+name+`","arguments":`+string(a)+`}}`)
	if status != http.StatusOK || m["result"] == nil {
		t.Fatalf("tools/call %s = %d %v", name, status, m)
	}
	res := m["result"].(map[string]any)
	text := res["content"].([]any)[0].(map[string]any)["text"].(string)
	return text, res["isError"].(bool)
}

func TestProtocol(t *testing.T) {
	f := newFixture(t)
	status, m := f.post(t, "mat_live", `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`)
	res, _ := m["result"].(map[string]any)
	if status != 200 || res["protocolVersion"] != "2025-03-26" || m["id"] != float64(1) {
		t.Errorf("initialize = %d %v", status, m)
	}
	if _, m = f.post(t, "mat_live", `{"jsonrpc":"2.0","id":"a","method":"initialize","params":{"protocolVersion":"1999-01-01"}}`); m["result"].(map[string]any)["protocolVersion"] != "2025-06-18" {
		t.Errorf("initialize with an unknown version = %v", m)
	}
	if status, m = f.post(t, "mat_live", `{"jsonrpc":"2.0","method":"notifications/initialized"}`); status != http.StatusAccepted || m != nil {
		t.Errorf("a notification = %d %v", status, m)
	}
	_, m = f.post(t, "mat_live", `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	var names []string
	for _, tl := range m["result"].(map[string]any)["tools"].([]any) {
		tool := tl.(map[string]any)
		names = append(names, tool["name"].(string))
		if tool["inputSchema"].(map[string]any)["type"] != "object" {
			t.Errorf("tool %v has no object input schema", tool["name"])
		}
	}
	if strings.Join(names, " ") != "create_merge_request get_merge_request get_pipeline_status" {
		t.Errorf("tools/list = %v", names)
	}
	if _, m = f.post(t, "mat_live", `{"jsonrpc":"2.0","id":3,"method":"ping"}`); m["result"] == nil {
		t.Errorf("ping = %v", m)
	}
	var audited []string
	for _, l := range strings.Split(strings.TrimSpace(f.audit.String()), "\n") {
		var a map[string]any
		json.Unmarshal([]byte(l), &a)
		if a["msg"] != "mcp call" || a["task"] != "t1" || a["member"] != "ana@example.com" {
			t.Errorf("audit line %s", l)
		}
		audited = append(audited, a["method"].(string))
	}
	if got := strings.Join(audited, " "); got != "initialize initialize tools/list ping" {
		t.Errorf("audited methods = %q, want each request but the notification", got)
	}

	for name, tc := range map[string]struct {
		ticket, body string
		status       int
		code         float64
	}{
		"unknown token":   {"mat_nope", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, 401, -32600},
		"no token":        {"", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, 401, -32600},
		"a batch":         {"mat_live", `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`, 400, -32600},
		"not JSON":        {"mat_live", `{`, 400, -32700},
		"unknown method":  {"mat_live", `{"jsonrpc":"2.0","id":1,"method":"resources/list"}`, 200, -32601},
		"unknown tool":    {"mat_live", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"delete_repo"}}`, 200, -32602},
		"malformed calls": {"mat_live", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":[]}`, 200, -32602},
	} {
		t.Run(name, func(t *testing.T) {
			status, m := f.post(t, tc.ticket, tc.body)
			e, _ := m["error"].(map[string]any)
			if status != tc.status || e == nil || e["code"] != tc.code {
				t.Errorf("= %d %v, want %d with code %v", status, m, tc.status, tc.code)
			}
		})
	}
	resp, err := http.Get(f.url)
	if err != nil || resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET = %v %v, want 405", resp.StatusCode, err)
	}
}

func TestTools(t *testing.T) {
	f := newFixture(t)
	for name, tc := range map[string]struct {
		ticket, tool string
		args         map[string]any
		isError      bool
		want         string
	}{
		"MR from main":              {"mat_live", "create_merge_request", map[string]any{"repo": "group/app-a", "source_branch": "main", "title": "x"}, true, `sandbox gateway: a merge request's source branch must be under agent/, not "main"`},
		"MR on a repo outside":      {"mat_live", "create_merge_request", map[string]any{"repo": "group/app-b", "source_branch": "agent/x", "title": "x"}, true, "sandbox gateway: gitlab.example/group/app-b is not a repository of the task's project"},
		"MR from an ended task":     {"mat_ended", "create_merge_request", map[string]any{"repo": "group/app-a", "source_branch": "agent/x", "title": "x"}, true, "sandbox gateway: " + policy.ReasonTaskEnded},
		"MR from a chat":            {"mat_chat", "create_merge_request", map[string]any{"repo": "group/app-a", "source_branch": "agent/x", "title": "x"}, true, "sandbox gateway: " + policy.ReasonNoIssue},
		"MR by a Reporter":          {"mat_reporter", "create_merge_request", map[string]any{"repo": "group/app-a", "source_branch": "agent/x", "title": "x"}, true, "sandbox gateway: bo@example.com (GitLab user bo) has Reporter access to gitlab.example/group/app-a; a merge request needs Developer or higher"},
		"a Reporter reads an MR":    {"mat_reporter", "get_merge_request", map[string]any{"repo": "group/app-a", "iid": 1}, false, `"iid": 1`},
		"no GitLab user reads":      {"mat_stranger", "get_merge_request", map[string]any{"repo": "group/app-a", "iid": 1}, true, "sandbox gateway: no GitLab user matches cy@example.com (the GitLab user's public email), so a read of gitlab.example/group/app-a is refused"},
		"MR without a title":        {"mat_live", "create_merge_request", map[string]any{"repo": "group/app-a", "source_branch": "agent/x"}, true, "repo, source_branch and title are required"},
		"read an MR outside":        {"mat_live", "get_merge_request", map[string]any{"repo": "group/app-b", "iid": 1}, true, "is not a repository of the task's project"},
		"pipeline, both selectors":  {"mat_live", "get_pipeline_status", map[string]any{"repo": "group/app-a", "branch": "agent/x", "merge_request_iid": 1}, true, "one of branch or merge_request_iid"},
		"pipeline outside":          {"mat_live", "get_pipeline_status", map[string]any{"repo": "group/app-b", "branch": "main"}, true, "is not a repository of the task's project"},
		"arguments of a wrong type": {"mat_live", "get_merge_request", map[string]any{"repo": "group/app-a", "iid": "one"}, true, "the arguments do not parse"},
		"an MR GitLab lacks":        {"mat_live", "get_merge_request", map[string]any{"repo": "group/app-a", "iid": 2}, true, "GitLab answered 404: 404 Project Not Found"},
		"a branch with no pipeline": {"mat_live", "get_pipeline_status", map[string]any{"repo": "group/app-a", "branch": "agent/none"}, false, `"pipeline": null`},
	} {
		t.Run(name, func(t *testing.T) {
			text, isError := f.callTool(t, tc.ticket, tc.tool, tc.args)
			if isError != tc.isError || !strings.Contains(text, tc.want) {
				t.Errorf("%s = %v %q, want %v with %q", tc.tool, isError, text, tc.isError, tc.want)
			}
		})
	}
	if len(f.gitlab.opened) != 0 {
		t.Fatalf("refused calls opened %v", f.gitlab.opened)
	}

	text, isError := f.callTool(t, "mat_live", "create_merge_request", map[string]any{"repo": "Group/App-A.git", "source_branch": "agent/x", "title": "Fix", "description": "d"})
	var mr forge.MergeRequest
	if isError || json.Unmarshal([]byte(text), &mr) != nil || mr.IID != 1 || mr.TargetBranch != "main" {
		t.Fatalf("create_merge_request = %v %s", isError, text)
	}
	want := map[string]string{"source_branch": "agent/x", "target_branch": "main", "title": "Fix",
		"description": "d\n\n---\nRequested by Ana Lima (ana@example.com) in Multica issue [ENG-12](http://multica.example/acme/issues/ENG-12); opened by the sandbox gateway for task t1."}
	if len(f.gitlab.opened) != 1 || !equal(f.gitlab.opened[0], want) {
		t.Errorf("GitLab was asked to open %v, want %v", f.gitlab.opened, want)
	}
	if text, isError = f.callTool(t, "mat_live", "create_merge_request", map[string]any{"repo": "group/app-a", "source_branch": "agent/x", "title": "Again"}); !isError || !strings.Contains(text, "GitLab answered 409: Another open merge request already exists") {
		t.Errorf("a second MR = %v %q", isError, text)
	}

	text, isError = f.callTool(t, "mat_live", "get_merge_request", map[string]any{"repo": "group/app-a", "iid": 1})
	if isError || json.Unmarshal([]byte(text), &mr) != nil || mr.HeadPipeline == nil || mr.HeadPipeline.Status != "success" {
		t.Errorf("get_merge_request = %v %s", isError, text)
	}
	for _, args := range []map[string]any{{"repo": "group/app-a", "branch": "agent/x"}, {"repo": "group/app-a", "merge_request_iid": 1}} {
		text, isError = f.callTool(t, "mat_live", "get_pipeline_status", args)
		var got struct{ Pipeline forge.Pipeline }
		if isError || json.Unmarshal([]byte(text), &got) != nil || got.Pipeline.Status != "success" || got.Pipeline.Ref != "agent/x" ||
			len(got.Pipeline.Jobs) != 1 || got.Pipeline.Jobs[0].Status != "success" || got.Pipeline.WebURL == "" {
			t.Errorf("get_pipeline_status %v = %v %s", args, isError, text)
		}
	}

	var results []string
	for _, l := range strings.Split(strings.TrimSpace(f.audit.String()), "\n") {
		var m map[string]any
		json.Unmarshal([]byte(l), &m)
		if m["tool"] == "create_merge_request" && m["task"] == "t1" {
			results = append(results, m["result"].(string))
		}
	}
	// The table's four calls of task t1 (the ended task is t1 too) run in any
	// order, then the MR, then the second one.
	if len(results) != 6 || strings.Join(results[4:], " ") != "ok error" || strings.Count(strings.Join(results[:4], " "), "denied") != 3 {
		t.Errorf("audit of create_merge_request by t1 = %v", results)
	}
	if strings.Contains(f.audit.String(), "mat_") || strings.Contains(f.audit.String(), forgeTicket) {
		t.Error("the audit carries a token")
	}
}

func equal(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}
