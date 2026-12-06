// Package mcp is the gateway's MCP server at /mcp: Streamable HTTP, each
// POST one JSON-RPC message answered with JSON (no event stream, no
// session). The agent's Multica task token is the bearer. Its tools open a
// merge request from an agent branch and read merge requests and
// pipelines, each on a repository of the task's project, as the policy
// decides.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"sandbox-gateway/forge"
	"sandbox-gateway/policy"
)

// Tasks tells the facts of the task a token names.
type Tasks interface {
	TaskFacts(ctx context.Context, ticket string) (policy.TaskFacts, error)
}

// Config is what New needs.
type Config struct {
	Tasks Tasks
	Forge *forge.GitLab
	// RepoHost is the host name Multica's repository URLs give the forge.
	RepoHost string
	// MulticaURL is the base URL of Multica's web app, for the issue's link
	// in a merge request's description; empty: no link.
	MulticaURL string
	// Audit gets one line per request of a known task (a notification
	// excepted). Log gets the errors.
	Audit, Log *slog.Logger
}

// New returns the handler of /mcp.
func New(cfg Config) http.Handler { return &server{cfg: cfg} }

type server struct{ cfg Config }

// The protocol versions served; the first is the newest.
var versions = []string{"2025-06-18", "2025-03-26", "2024-11-05"}

// maxMessage bounds one JSON-RPC message.
const maxMessage = 1 << 20

type message struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// JSON-RPC error codes.
const (
	parseError     = -32700
	invalidRequest = -32600
	methodNotFound = -32601
	invalidParams  = -32602
)

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		http.Error(w, "the sandbox gateway's MCP takes POST only", http.StatusMethodNotAllowed)
		return
	}
	ticket, _ := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	facts, err := s.cfg.Tasks.TaskFacts(r.Context(), strings.TrimSpace(ticket))
	if err != nil {
		s.cfg.Log.Error("read the task of a token", "error", err)
		answer(w, http.StatusServiceUnavailable, nil, nil, &rpcError{invalidRequest, "sandbox gateway: Multica's database cannot be read"})
		return
	}
	if facts.State == policy.TaskUnknown {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		answer(w, http.StatusUnauthorized, nil, nil, &rpcError{invalidRequest, "sandbox gateway: " + policy.ReasonUnknownTask})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxMessage))
	if err != nil {
		answer(w, http.StatusRequestEntityTooLarge, nil, nil, &rpcError{invalidRequest, "the message is too large"})
		return
	}
	if b := strings.TrimSpace(string(body)); strings.HasPrefix(b, "[") {
		answer(w, http.StatusBadRequest, nil, nil, &rpcError{invalidRequest, "batches are not supported"})
		return
	}
	var m message
	if err := json.Unmarshal(body, &m); err != nil {
		answer(w, http.StatusBadRequest, nil, nil, &rpcError{parseError, "the message is not JSON-RPC"})
		return
	}
	if len(m.ID) == 0 || m.Method == "" {
		// A notification, or an answer to a request this server never sends.
		w.WriteHeader(http.StatusAccepted)
		return
	}
	result, rerr := s.handle(r.Context(), facts, m)
	if m.Method != "tools/call" || rerr != nil {
		// A tool call that ran audits itself, with its tool and result.
		attrs := []any{"task", facts.TaskID, "member", memberOf(facts), "method", m.Method}
		if rerr != nil {
			attrs = append(attrs, "reason", rerr.Message)
		}
		s.cfg.Audit.Info("mcp call", attrs...)
	}
	answer(w, http.StatusOK, m.ID, result, rerr)
}

func memberOf(facts policy.TaskFacts) string {
	if facts.Member == nil {
		return ""
	}
	return facts.Member.Email
}

func (s *server) handle(ctx context.Context, facts policy.TaskFacts, m message) (any, *rpcError) {
	switch m.Method {
	case "initialize":
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		json.Unmarshal(m.Params, &p)
		v := versions[0]
		if slices.Contains(versions, p.ProtocolVersion) {
			v = p.ProtocolVersion
		}
		return map[string]any{
			"protocolVersion": v,
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"serverInfo":      map[string]string{"name": "sandbox-gateway", "version": "0.1.0"},
			"instructions": "Merge requests and CI status on GitLab, for the repositories of your task's project. " +
				"Push your work to a branch under agent/ (git push origin HEAD:agent/<name>) before you open a merge request from it.",
		}, nil
	case "ping":
		return map[string]any{}, nil
	case "tools/list":
		list := make([]map[string]any, len(tools))
		for i, t := range tools {
			list[i] = map[string]any{"name": t.name, "description": t.description, "inputSchema": json.RawMessage(t.schema)}
		}
		return map[string]any{"tools": list}, nil
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			return nil, &rpcError{invalidParams, "tools/call takes {name, arguments}"}
		}
		i := slices.IndexFunc(tools, func(t tool) bool { return t.name == p.Name })
		if i < 0 {
			return nil, &rpcError{invalidParams, fmt.Sprintf("no tool %q", p.Name)}
		}
		return s.call(ctx, facts, tools[i], p.Arguments), nil
	}
	return nil, &rpcError{methodNotFound, fmt.Sprintf("no method %q", m.Method)}
}

// call runs a tool and audits it. Every failure is a tool result with
// isError, its text the reason.
func (s *server) call(ctx context.Context, facts policy.TaskFacts, t tool, args json.RawMessage) map[string]any {
	start := time.Now()
	var (
		a   arguments
		out any
		err error
	)
	if len(args) > 0 {
		err = json.Unmarshal(args, &a)
	}
	if err != nil {
		err = fmt.Errorf("the arguments do not parse: %w", err)
	} else {
		out, err = t.run(ctx, s, facts, a)
	}
	repo := policy.RepoOf(s.cfg.RepoHost, a.Repo).Path
	attrs := []any{"task", facts.TaskID, "member", memberOf(facts), "method", "tools/call", "tool", t.name, "repo", repo, "duration_ms", time.Since(start).Milliseconds()}
	var denied denial
	switch {
	case errors.As(err, &denied):
		s.cfg.Audit.Info("mcp call", append(attrs, "result", "denied", "reason", string(denied))...)
		return toolResult(true, "sandbox gateway: "+string(denied))
	case err != nil:
		s.cfg.Audit.Info("mcp call", append(attrs, "result", "error", "reason", err.Error())...)
		return toolResult(true, err.Error())
	}
	s.cfg.Audit.Info("mcp call", append(attrs, "result", "ok")...)
	b, _ := json.MarshalIndent(out, "", "  ")
	return toolResult(false, string(b))
}

func toolResult(isError bool, text string) map[string]any {
	return map[string]any{"content": []map[string]string{{"type": "text", "text": text}}, "isError": isError}
}

// denial is the policy's reason for refusing a tool call.
type denial string

func (d denial) Error() string { return string(d) }

// decide returns the policy's denial of req, or nil, once it has learned
// what the policy needs of req's repository.
func (s *server) decide(ctx context.Context, facts policy.TaskFacts, req policy.Request) error {
	if facts.State == policy.TaskLive && facts.Member != nil {
		t, err := s.cfg.Forge.Target(ctx, facts.Member.Email, req.Repo.Path)
		if err != nil {
			return fmt.Errorf("GitLab cannot be read: %w", err)
		}
		facts.Target = t
	}
	if d := policy.Decide(facts, req); !d.Allow {
		return denial(d.Reason)
	}
	return nil
}

// arguments are every tool's arguments; each tool reads its own.
type arguments struct {
	Repo            string `json:"repo"`
	SourceBranch    string `json:"source_branch"`
	Title           string `json:"title"`
	Description     string `json:"description"`
	IID             int    `json:"iid"`
	Branch          string `json:"branch"`
	MergeRequestIID int    `json:"merge_request_iid"`
}

type tool struct {
	name, description, schema string
	run                       func(ctx context.Context, s *server, facts policy.TaskFacts, a arguments) (any, error)
}

const repoProperty = `"repo": {"type": "string", "description": "The GitLab project path, as in the clone URL http://<gateway>/git/<path>.git, e.g. group/app"}`

var tools = []tool{
	{
		name:        "create_merge_request",
		description: "Open a merge request from a branch under agent/ (pushed already) into the project's default branch. Returns the merge request.",
		schema: `{"type": "object", "properties": {` + repoProperty + `,
			"source_branch": {"type": "string", "description": "The branch to merge, under agent/, e.g. agent/fix-login"},
			"title": {"type": "string"},
			"description": {"type": "string"}},
			"required": ["repo", "source_branch", "title"]}`,
		run: func(ctx context.Context, s *server, facts policy.TaskFacts, a arguments) (any, error) {
			if a.Repo == "" || a.SourceBranch == "" || a.Title == "" {
				return nil, errors.New("repo, source_branch and title are required")
			}
			repo := policy.RepoOf(s.cfg.RepoHost, a.Repo)
			if err := s.decide(ctx, facts, policy.Request{Kind: policy.OpenMergeRequest, Repo: repo, Branch: a.SourceBranch}); err != nil {
				return nil, err
			}
			target, err := s.cfg.Forge.DefaultBranch(ctx, repo.Path)
			if err != nil {
				return nil, err
			}
			return s.cfg.Forge.CreateMergeRequest(ctx, repo.Path, a.SourceBranch, target, a.Title, s.description(facts, a.Description))
		},
	},
	{
		name:        "get_merge_request",
		description: "Read a merge request: its state, merge status, branches and head pipeline.",
		schema: `{"type": "object", "properties": {` + repoProperty + `,
			"iid": {"type": "integer", "description": "The merge request's number in the project (!iid)"}},
			"required": ["repo", "iid"]}`,
		run: func(ctx context.Context, s *server, facts policy.TaskFacts, a arguments) (any, error) {
			if a.Repo == "" || a.IID <= 0 {
				return nil, errors.New("repo and iid are required")
			}
			repo := policy.RepoOf(s.cfg.RepoHost, a.Repo)
			if err := s.decide(ctx, facts, policy.Request{Kind: policy.RepoRead, Repo: repo}); err != nil {
				return nil, err
			}
			return s.cfg.Forge.MergeRequest(ctx, repo.Path, a.IID)
		},
	},
	{
		name:        "get_pipeline_status",
		description: "The latest CI pipeline of a branch or of a merge request, and its jobs' status. Give branch or merge_request_iid.",
		schema: `{"type": "object", "properties": {` + repoProperty + `,
			"branch": {"type": "string"},
			"merge_request_iid": {"type": "integer"}},
			"required": ["repo"]}`,
		run: func(ctx context.Context, s *server, facts policy.TaskFacts, a arguments) (any, error) {
			if a.Repo == "" || (a.Branch == "") == (a.MergeRequestIID <= 0) {
				return nil, errors.New("repo and one of branch or merge_request_iid are required")
			}
			repo := policy.RepoOf(s.cfg.RepoHost, a.Repo)
			if err := s.decide(ctx, facts, policy.Request{Kind: policy.RepoRead, Repo: repo}); err != nil {
				return nil, err
			}
			p, err := s.cfg.Forge.LatestPipeline(ctx, repo.Path, a.Branch, a.MergeRequestIID)
			if err != nil {
				return nil, err
			}
			if p == nil {
				return map[string]any{"pipeline": nil, "message": "no pipeline yet"}, nil
			}
			return map[string]any{"pipeline": p}, nil
		},
	},
}

// description is the agent's description of a merge request, followed by
// the gateway's own last line: who asked for the work and on which issue.
func (s *server) description(f policy.TaskFacts, agents string) string {
	issue := f.IssueKey
	if s.cfg.MulticaURL != "" && f.WorkspaceSlug != "" {
		issue = fmt.Sprintf("[%s](%s/%s/issues/%s)", f.IssueKey, strings.TrimSuffix(s.cfg.MulticaURL, "/"),
			url.PathEscape(f.WorkspaceSlug), url.PathEscape(f.IssueKey))
	}
	who := f.Member.Email
	if f.Member.Name != "" {
		who = f.Member.Name + " (" + who + ")"
	}
	line := fmt.Sprintf("Requested by %s in Multica issue %s; opened by the sandbox gateway for task %s.", who, issue, f.TaskID)
	if strings.TrimSpace(agents) == "" {
		return line
	}
	return strings.TrimRight(agents, "\n") + "\n\n---\n" + line
}

// answer writes one JSON-RPC response.
func answer(w http.ResponseWriter, status int, id json.RawMessage, result any, rerr *rpcError) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	resp := map[string]any{"jsonrpc": "2.0", "id": id}
	if rerr != nil {
		resp["error"] = rerr
	} else {
		resp["result"] = result
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(resp)
}
