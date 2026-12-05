// Package forge calls GitLab's REST API (v4) with the gateway's own token:
// the merge requests and pipelines the MCP tools read and open.
package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// GitLab is a GitLab instance and the gateway's token for it.
type GitLab struct {
	base   *url.URL
	token  string
	client *http.Client
}

// New returns the client of the GitLab at base. A nil transport means
// http.DefaultTransport.
func New(base *url.URL, token string, transport http.RoundTripper) *GitLab {
	return &GitLab{base: base, token: token, client: &http.Client{Transport: transport}}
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
	req.Header.Set("PRIVATE-TOKEN", g.token)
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
