package manager_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

const (
	pluginCredentialPath = "/api/daemon/tasks/t1/plugin-mcp/plugin:inst:hook/credential"
	pluginHooksPath      = "/api/daemon/tasks/t1/plugin-hooks"
	workspaceDaemonToken = "mdt_workspace_daemon_token"
)

// enqueueClaim adds a task whose claim carries the plugin fields as Multica
// sends them: a daemon token for the whole workspace beside the plugin MCP
// connections and the hook tools.
func (f *fakeMultica) enqueueClaim(id string, extra map[string]any) {
	task := map[string]any{
		"id": id, "agent_id": "agent-1", "runtime_id": "runtime-a",
		"workspace_id": harnessWorkspaceID, "issue_id": "issue-" + id,
		"initiator_email":         "alice@example.com",
		"auth_token":              "mat_task",
		"remote_mcp_daemon_token": workspaceDaemonToken,
		"agent":                   map[string]any{"skill_refs": []any{map[string]any{"id": "s1"}}},
	}
	for k, v := range extra {
		task[k] = v
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queue = append(f.queue, task)
}

var (
	pluginConnections = []any{map[string]any{"contribution_id": "plugin:inst:hook", "endpoint": "https://mcp.example.com/mcp", "credential_header": "Authorization"}}
	pluginHookTools   = []any{map[string]any{"installation_id": "inst", "hook_key": "hk", "name": "x"}}
)

// claimed plays the pod's claim and returns the raw task it was handed.
func (p *simPod) claimed() (map[string]json.RawMessage, string) {
	p.h.t.Helper()
	p.h.dispatch()
	status, raw := p.call(http.MethodPost, "/api/daemon/tasks/claim", map[string]any{
		"daemon_id": "pod-" + p.name, "runtime_ids": []string{"runtime-a"}, "max_tasks": 4,
	})
	var resp struct {
		Tasks []map[string]json.RawMessage `json:"tasks"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || status != http.StatusOK || len(resp.Tasks) != 1 {
		p.h.t.Fatalf("claim: status %d, %d tasks: %s (%v)", status, len(resp.Tasks), raw, err)
	}
	return resp.Tasks[0], string(raw)
}

// callWith sends one request with ticket as its bearer and returns the status
// and body.
func (p *simPod) callWith(ticket, method, path string) (int, string) {
	p.h.t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, p.h.podAPI.URL+path, bytes.NewReader([]byte("{}")))
	if err != nil {
		p.h.t.Fatal(err)
	}
	if ticket != "" {
		req.Header.Set("Authorization", "Bearer "+ticket)
	}
	resp, err := p.client.Do(req)
	if err != nil {
		p.h.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, strings.TrimSpace(string(body))
}

// The daemon calls for plugin MCP credentials and plugin hooks with the token
// its claim names. A task with plugin MCP connections or hook tools names the
// pod's own, so those calls reach the manager as the pod's, and the daemon
// token for the workspace Multica minted never enters the pod.
func TestAPluginTaskIsHandedThePodsOwnTokenAndNoWorkspaceDaemonToken(t *testing.T) {
	t.Parallel()
	for name, extra := range map[string]map[string]any{
		"connections and hook tools": {"remote_mcp_connections": pluginConnections, "plugin_hook_tools": pluginHookTools},
		"hook tools alone":           {"plugin_hook_tools": pluginHookTools},
		"connections alone":          {"remote_mcp_connections": pluginConnections},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newHarness(t, 1)
			pod := h.newPod("pool-0")
			h.upstream.enqueueClaim("t1", extra)
			pod.start()
			task, raw := pod.claimed()

			if got := string(task["remote_mcp_daemon_token"]); got != `"`+pod.ticket+`"` {
				t.Fatalf("remote_mcp_daemon_token = %s, want the pod's token", got)
			}
			if strings.Contains(raw, "mdt_") {
				t.Fatalf("the pod was handed the workspace's daemon token: %s", raw)
			}
			// Everything else is as Multica sent it.
			for k, v := range extra {
				want, _ := json.Marshal(v)
				if string(task[k]) != string(want) {
					t.Errorf("%s = %s, want %s", k, task[k], want)
				}
			}
			if got := string(task["agent"]); got != `{"skill_refs":[{"id":"s1"}]}` {
				t.Errorf("agent = %s", got)
			}
			if got := string(task["auth_token"]); got != `"mat_task"` {
				t.Errorf("auth_token = %s", got)
			}
		})
	}
}

// With neither plugin MCP connections nor hook tools the daemon never uses the
// token, so the pod gets none, not even an empty one.
func TestATaskWithoutPluginsIsHandedNoDaemonToken(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1)
	pod := h.newPod("pool-0")
	h.upstream.enqueueClaim("t1", map[string]any{"remote_mcp_connections": []any{}, "plugin_hook_tools": nil})
	pod.start()
	task, raw := pod.claimed()

	if tok, ok := task["remote_mcp_daemon_token"]; ok {
		t.Fatalf("remote_mcp_daemon_token = %s, want the field removed", tok)
	}
	if strings.Contains(raw, "mdt_") {
		t.Fatalf("the pod was handed the workspace's daemon token: %s", raw)
	}
	if got := string(task["auth_token"]); got != `"mat_task"` {
		t.Errorf("auth_token = %s", got)
	}
}

// The credential and plugin-hooks calls with the pod's token are the pod's
// reports on its task: Multica sees them under the account's PAT, as it sees
// start, and the pod gets its answer.
func TestPluginCallsOfTheTasksPodAreRelayedWithTheAccountPAT(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 1)
	pod := h.newPod("pool-0")
	h.upstream.enqueueClaim("t1", map[string]any{"remote_mcp_connections": pluginConnections, "plugin_hook_tools": pluginHookTools})
	pod.start()
	task, _ := pod.claimed()
	var token string
	_ = json.Unmarshal(task["remote_mcp_daemon_token"], &token)

	h.upstream.intercept(func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case pluginCredentialPath:
			writeJSON(w, map[string]any{"header": "Authorization", "value": "Bearer sealed-" + r.Header.Get("Authorization")})
		case pluginHooksPath:
			writeJSON(w, map[string]any{"result": "hook-ok " + r.Header.Get("Authorization")})
		default:
			return false
		}
		return true
	})

	status, body := pod.callWith(token, http.MethodGet, pluginCredentialPath)
	if want := "Bearer sealed-Bearer " + harnessPAT; status != http.StatusOK || !strings.Contains(body, want) {
		t.Fatalf("credential: status %d, body %s, want it relayed and answered under the PAT", status, body)
	}
	status, body = pod.callWith(token, http.MethodPost, pluginHooksPath)
	if want := "hook-ok Bearer " + harnessPAT; status != http.StatusOK || !strings.Contains(body, want) {
		t.Fatalf("plugin-hooks: status %d, body %s, want it relayed and answered under the PAT", status, body)
	}
	if n := h.upstream.callCount("GET "+pluginCredentialPath) + h.upstream.callCount("POST "+pluginHooksPath); n != 2 {
		t.Fatalf("%d plugin calls reached Multica, want 2", n)
	}
}

// Only the pod that holds the task may make them: another pod's token, a task
// the pod does not hold, the workspace's daemon token and no token reach no
// further than the manager.
func TestPluginCallsOfAnotherPodOrTaskAreRefused(t *testing.T) {
	t.Parallel()
	h := newHarness(t, 2)
	h.upstream.enqueueClaim("t1", map[string]any{"remote_mcp_connections": pluginConnections, "plugin_hook_tools": pluginHookTools})
	a, b := h.newPod("pool-0"), h.newPod("pool-1")
	a.start()
	b.start()
	// The harness places the task on one of the two; call it owner.
	var owner, other *simPod
	for _, p := range []*simPod{a, b} {
		p.h.dispatch()
		if ids := p.pollBatch(); len(ids) == 1 {
			owner = p
		} else {
			other = p
		}
	}
	if owner == nil || other == nil {
		t.Fatal("the task was not handed to exactly one pod")
	}

	for _, c := range []struct {
		name, ticket, path, method string
		want                       int
	}{
		{"another pod's token, credential", other.ticket, pluginCredentialPath, http.MethodGet, http.StatusForbidden},
		{"another pod's token, plugin-hooks", other.ticket, pluginHooksPath, http.MethodPost, http.StatusForbidden},
		{"the owner's token, a task it does not hold", owner.ticket, "/api/daemon/tasks/t2/plugin-hooks", http.MethodPost, http.StatusForbidden},
		{"the owner's token, another task's credential", owner.ticket, "/api/daemon/tasks/t2/plugin-mcp/plugin:inst:hook/credential", http.MethodGet, http.StatusForbidden},
		{"the workspace daemon token", workspaceDaemonToken, pluginHooksPath, http.MethodPost, http.StatusUnauthorized},
		{"no token", "", pluginHooksPath, http.MethodPost, http.StatusUnauthorized},
	} {
		if status, body := owner.callWith(c.ticket, c.method, c.path); status != c.want {
			t.Errorf("%s: status %d (%s), want %d", c.name, status, body, c.want)
		}
	}
	if n := h.upstream.callCount("GET "+pluginCredentialPath) + h.upstream.callCount("POST "+pluginHooksPath) +
		h.upstream.callCount("POST /api/daemon/tasks/t2/plugin-hooks") + h.upstream.callCount("GET /api/daemon/tasks/t2/plugin-mcp/plugin:inst:hook/credential"); n != 0 {
		t.Fatalf("%d refused plugin calls reached Multica", n)
	}
}
