// Package forge calls GitLab's REST API (v4) with the gateway's own token:
// what the policy needs to know of a repository (Target), and the merge
// requests and pipelines the MCP tools read and open.
package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"sandbox-gateway/policy"
)

// GitLab is a GitLab instance and the gateway's token for it.
type GitLab struct {
	base     *url.URL
	ticket   string
	match    UserMatch
	ciConfig map[string]bool
	client   *http.Client
}

// Config is what New needs.
type Config struct {
	// Base is GitLab's base URL; Token the gateway's token for it.
	Base   *url.URL
	Ticket string
	// Users is how a member's email maps to a GitLab user.
	Users UserMatch
	// CIConfigProjects are the paths of the projects that hold the agents'
	// projects' CI configuration.
	CIConfigProjects []string
	// Transport carries the calls. Nil means http.DefaultTransport.
	Transport http.RoundTripper
}

// New returns the client of the GitLab cfg names.
func New(cfg Config) *GitLab {
	g := &GitLab{base: cfg.Base, ticket: cfg.Ticket, match: cfg.Users, ciConfig: map[string]bool{}, client: &http.Client{Transport: cfg.Transport}}
	for _, p := range cfg.CIConfigProjects {
		g.ciConfig[policy.RepoOf("", p).Path] = true
	}
	return g
}

// UserMatch is how the gateway finds the GitLab user of a member's email
// (GATEWAY_GITLAB_USER_MATCH). A token without admin rights cannot see a
// user's private emails: GitLab's user search matches only public ones for
// it, and no members API shows an email. So either every user sets the
// email Multica knows as their public email in GitLab (the default), or
// GitLab usernames are the local parts of the company's emails (as with
// LDAP or SSO). An admin token also matches private emails by default.
type UserMatch struct {
	// Domain, when set, maps <name>@<Domain> to the GitLab user <name>, and
	// an email in any other domain to none.
	Domain string
}

// ParseUserMatch reads GATEWAY_GITLAB_USER_MATCH: "" or "email" for the
// public email, "username@<domain>" for usernames from emails in <domain>.
func ParseUserMatch(s string) (UserMatch, error) {
	switch {
	case s == "" || s == "email":
		return UserMatch{}, nil
	case strings.HasPrefix(s, "username@") && len(s) > len("username@") && !strings.ContainsAny(s[len("username@"):], "@/ "):
		return UserMatch{Domain: strings.ToLower(s[len("username@"):])}, nil
	}
	return UserMatch{}, fmt.Errorf(`GATEWAY_GITLAB_USER_MATCH must be "email" or "username@<domain>", got %q`, s)
}

func (m UserMatch) String() string {
	if m.Domain != "" {
		return "GitLab username = the local part of an @" + m.Domain + " email"
	}
	return "the GitLab user's public email"
}

// Target tells the policy what it needs of the project at path for a
// request of the member with email: the member's GitLab user and its role
// on the project. It asks GitLab afresh every time; nothing is cached.
func (g *GitLab) Target(ctx context.Context, email, path string) (policy.Target, error) {
	t := policy.Target{UserRule: g.match.String(), CIConfig: g.ciConfig[policy.RepoOf("", path).Path]}
	u, err := g.user(ctx, email)
	if err != nil || u == nil {
		return t, err
	}
	t.User = u.Username
	var m struct {
		AccessLevel int    `json:"access_level"`
		State       string `json:"state"`
	}
	err = g.do(ctx, http.MethodGet, project(path)+"/members/all/"+strconv.Itoa(u.ID), nil, nil, &m)
	var gerr *Error
	switch {
	case errors.As(err, &gerr) && gerr.Status == http.StatusNotFound:
		return t, nil
	case err != nil:
		return t, err
	case m.State == "active":
		t.Access = policy.Access(m.AccessLevel)
	}
	return t, nil
}

type user struct {
	ID          int    `json:"id"`
	Username    string `json:"username"`
	State       string `json:"state"`
	PublicEmail string `json:"public_email"`
	// Email is shown to admin tokens only.
	Email string `json:"email"`
}

// user is the active GitLab user email maps to, or nil.
func (g *GitLab) user(ctx context.Context, email string) (*user, error) {
	var list []user
	if g.match.Domain != "" {
		name, domain, ok := strings.Cut(strings.ToLower(email), "@")
		if !ok || domain != g.match.Domain || name == "" {
			return nil, nil
		}
		if err := g.do(ctx, http.MethodGet, "/users", url.Values{"username": {name}}, nil, &list); err != nil {
			return nil, err
		}
	} else {
		if err := g.do(ctx, http.MethodGet, "/users", url.Values{"search": {email}, "per_page": {"100"}}, nil, &list); err != nil {
			return nil, err
		}
		list = slices.DeleteFunc(list, func(u user) bool {
			return !strings.EqualFold(u.PublicEmail, email) && !strings.EqualFold(u.Email, email)
		})
	}
	list = slices.DeleteFunc(list, func(u user) bool { return u.State != "active" })
	switch len(list) {
	case 0:
		return nil, nil
	case 1:
		return &list[0], nil
	}
	return nil, fmt.Errorf("%d GitLab users match %s", len(list), email)
}

// Error is an answer of GitLab's other than 2xx.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("GitLab answered %d: %s", e.Status, e.Message) }

// MergeRequest is what the tools tell of a merge request.
type MergeRequest struct {
	IID                 int          `json:"iid"`
	Title               string       `json:"title"`
	State               string       `json:"state"`
	DetailedMergeStatus string       `json:"detailed_merge_status"`
	SourceBranch        string       `json:"source_branch"`
	TargetBranch        string       `json:"target_branch"`
	SHA                 string       `json:"sha"`
	WebURL              string       `json:"web_url"`
	HeadPipeline        *PipelineRef `json:"head_pipeline"`
}

// PipelineRef names a pipeline and its status.
type PipelineRef struct {
	ID     int    `json:"id"`
	Status string `json:"status"`
}

// Pipeline is a pipeline and its jobs.
type Pipeline struct {
	ID     int    `json:"id"`
	Status string `json:"status"`
	Ref    string `json:"ref"`
	SHA    string `json:"sha"`
	WebURL string `json:"web_url"`
	Jobs   []Job  `json:"jobs"`
}

// Job is one job of a pipeline.
type Job struct {
	ID     int    `json:"id"`
	Name   string `json:"name"`
	Stage  string `json:"stage"`
	Status string `json:"status"`
}

// DefaultBranch is the default branch of the project at path.
func (g *GitLab) DefaultBranch(ctx context.Context, path string) (string, error) {
	var p struct {
		DefaultBranch string `json:"default_branch"`
	}
	if err := g.do(ctx, http.MethodGet, project(path), nil, nil, &p); err != nil {
		return "", err
	}
	if p.DefaultBranch == "" {
		return "", fmt.Errorf("%s has no default branch", path)
	}
	return p.DefaultBranch, nil
}

// CreateMergeRequest opens a merge request in the project at path.
func (g *GitLab) CreateMergeRequest(ctx context.Context, path, source, target, title, description string) (MergeRequest, error) {
	var mr MergeRequest
	body := map[string]string{"source_branch": source, "target_branch": target, "title": title, "description": description}
	err := g.do(ctx, http.MethodPost, project(path)+"/merge_requests", nil, body, &mr)
	return mr, err
}

// MergeRequest reads merge request iid of the project at path.
func (g *GitLab) MergeRequest(ctx context.Context, path string, iid int) (MergeRequest, error) {
	var mr MergeRequest
	err := g.do(ctx, http.MethodGet, project(path)+"/merge_requests/"+strconv.Itoa(iid), nil, nil, &mr)
	return mr, err
}

// LatestPipeline is the newest pipeline of a branch, or of a merge request
// when iid is not 0, with its jobs; nil when there is none.
func (g *GitLab) LatestPipeline(ctx context.Context, path, branch string, iid int) (*Pipeline, error) {
	var list []Pipeline
	var err error
	if iid != 0 {
		err = g.do(ctx, http.MethodGet, project(path)+"/merge_requests/"+strconv.Itoa(iid)+"/pipelines", url.Values{"per_page": {"1"}}, nil, &list)
	} else {
		q := url.Values{"ref": {branch}, "order_by": {"id"}, "sort": {"desc"}, "per_page": {"1"}}
		err = g.do(ctx, http.MethodGet, project(path)+"/pipelines", q, nil, &list)
	}
	if err != nil || len(list) == 0 {
		return nil, err
	}
	p := list[0]
	if p.WebURL == "" || p.Ref == "" {
		// The list of a merge request's pipelines leaves fields out.
		if err := g.do(ctx, http.MethodGet, project(path)+"/pipelines/"+strconv.Itoa(p.ID), nil, nil, &p); err != nil {
			return nil, err
		}
	}
	p.Jobs = []Job{}
	err = g.do(ctx, http.MethodGet, project(path)+"/pipelines/"+strconv.Itoa(p.ID)+"/jobs", url.Values{"per_page": {"100"}}, nil, &p.Jobs)
	return &p, err
}

// project is the API path of the project at path.
func project(path string) string { return "/projects/" + url.PathEscape(path) }

func (g *GitLab) do(ctx context.Context, method, path string, query url.Values, body, out any) error {
	u, err := url.Parse(strings.TrimSuffix(g.base.String(), "/") + "/api/v4" + path)
	if err != nil {
		return err
	}
	u.RawQuery = query.Encode()
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), rd)
	if err != nil {
		return err
	}
	req.Header.Set("PRIVATE-TOKEN", g.ticket)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := g.client.Do(req)
	if err != nil {
		return fmt.Errorf("call GitLab: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("read GitLab's answer: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		return &Error{Status: resp.StatusCode, Message: message(b)}
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("read GitLab's answer: %w", err)
	}
	return nil
}

// message is the error GitLab's body states: {"message": string, list or
// object} or {"error": string}.
func message(b []byte) string {
	var e struct {
		Message json.RawMessage `json:"message"`
		Error   string          `json:"error"`
	}
	if json.Unmarshal(b, &e) != nil {
		return strings.TrimSpace(string(b[:min(len(b), 200)]))
	}
	if e.Error != "" {
		return e.Error
	}
	var s string
	if json.Unmarshal(e.Message, &s) == nil {
		return s
	}
	var list []string
	if json.Unmarshal(e.Message, &list) == nil {
		return strings.Join(list, "; ")
	}
	return string(e.Message)
}
