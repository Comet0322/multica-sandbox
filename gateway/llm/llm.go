// Package llm is the gateway's LLM reverse proxy. An agent calls /llm/...
// with its Multica task token as its credential; the proxy finds the member
// behind the task, asks the policy, and forwards the call to the one LLM
// upstream (LiteLLM) at the same path under its base URL, with that member's
// virtual key in place of the token. The proxy does not read the API format:
// whatever path the upstream serves works. Responses, server-sent events
// included, stream through unbuffered.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"time"

	"sandbox-gateway/policy"
)

// Prefix is the path the proxy serves; what follows it is the upstream's
// path.
const Prefix = "/llm"

// Tasks tells the facts of the task a token names.
type Tasks interface {
	TaskFacts(ctx context.Context, ticket string) (policy.TaskFacts, error)
}

// Keys gives a member's LLM key, "" when the gateway holds none.
type Keys interface {
	Key(ctx context.Context, email string) (string, error)
}

// MaxBody is the largest request body the proxy forwards.
const MaxBody = 64 << 20

// Config is what New needs.
type Config struct {
	Tasks Tasks
	Keys  Keys
	// Upstream is the LLM upstream's base URL; /llm/<path> goes to
	// Upstream/<path>.
	Upstream *url.URL
	// Transport carries the calls upstream. Nil means
	// http.DefaultTransport.
	Transport http.RoundTripper
	// Audit gets one line per call. Log gets the errors.
	Audit, Log *slog.Logger
}

// New returns the handler of Prefix + "/".
func New(cfg Config) http.Handler {
	return http.StripPrefix(Prefix, &proxy{cfg: cfg})
}

type proxy struct{ cfg Config }

// call is what the audit line tells of one call.
type call struct {
	start  time.Time
	facts  policy.TaskFacts
	path   string
	model  string
	reason string
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c := call{start: time.Now(), path: r.URL.Path}
	rec := &recorder{ResponseWriter: w}
	defer func() { p.audit(c, rec) }()

	facts, err := p.cfg.Tasks.TaskFacts(r.Context(), credential(r))
	if err != nil {
		p.cfg.Log.Error("read the task of a token", "error", err)
		c.reason = "Multica's database cannot be read"
		deny(rec, http.StatusServiceUnavailable, "api_error", c.reason)
		return
	}
	var key string
	if facts.Member != nil {
		key, err = p.cfg.Keys.Key(r.Context(), facts.Member.Email)
		if err != nil {
			p.cfg.Log.Error("read a member's key", "task", facts.TaskID, "error", err)
			c.facts, c.reason = facts, "the key database cannot be read"
			deny(rec, http.StatusServiceUnavailable, "api_error", c.reason)
			return
		}
		facts.Member.HasLLMKey = key != ""
	}
	c.facts = facts
	d := policy.Decide(facts, policy.Request{Kind: policy.LLM})
	if !d.Allow {
		c.reason = d.Reason
		if d.Reason == policy.ReasonUnknownTask {
			deny(rec, http.StatusUnauthorized, "authentication_error", d.Reason)
		} else {
			deny(rec, http.StatusForbidden, "permission_error", d.Reason)
		}
		return
	}

	body, err := io.ReadAll(http.MaxBytesReader(rec, r.Body, MaxBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			c.reason = "the request body is too large"
			deny(rec, http.StatusRequestEntityTooLarge, "request_too_large", c.reason)
		} else {
			c.reason = "the request body could not be read"
			deny(rec, http.StatusBadRequest, "invalid_request_error", c.reason)
		}
		return
	}
	c.model = model(body)
	r.Body = io.NopCloser(bytes.NewReader(body))

	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(p.cfg.Upstream)
			pr.Out.Header.Del("X-Api-Key")
			pr.Out.Header.Set("Authorization", "Bearer "+key)
		},
		Transport:     p.cfg.Transport,
		FlushInterval: -1,
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			p.cfg.Log.Error("call the LLM upstream", "error", err)
			c.reason = "the upstream cannot be reached"
			deny(w, http.StatusBadGateway, "api_error", c.reason)
		},
	}
	rp.ServeHTTP(rec, r)
}

func (p *proxy) audit(c call, rec *recorder) {
	member := ""
	if c.facts.Member != nil {
		member = c.facts.Member.Email
	}
	attrs := []any{
		"task", c.facts.TaskID,
		"member", member,
		"path", c.path,
		"model", c.model,
		"status", rec.status,
		"duration_ms", time.Since(c.start).Milliseconds(),
	}
	if rec.contentType != "" {
		attrs = append(attrs, "content_type", rec.contentType)
	}
	if c.reason != "" {
		attrs = append(attrs, "reason", c.reason)
	}
	p.cfg.Audit.Info("llm call", attrs...)
}

// credential is the agent's task token: the bearer of Authorization (as an
// OpenAI client and ANTHROPIC_AUTH_TOKEN send it), else x-api-key (as
// ANTHROPIC_API_KEY sends it).
func credential(r *http.Request) string {
	if t, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
		return strings.TrimSpace(t)
	}
	return strings.TrimSpace(r.Header.Get("X-Api-Key"))
}

// model is the model a JSON request body names, or "".
func model(body []byte) string {
	var b struct {
		Model string `json:"model"`
	}
	if json.Unmarshal(body, &b) != nil {
		return ""
	}
	return b.Model
}

// deny answers with an error both Anthropic's and OpenAI's clients show:
// each reads error.message.
func deny(w http.ResponseWriter, status int, kind, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{
		"type":  "error",
		"error": map[string]string{"type": kind, "message": "sandbox gateway: " + reason},
	})
}

// recorder keeps the status and the media type of the response
// (text/event-stream for a stream). Unwrap lets the reverse proxy flush
// through it.
type recorder struct {
	http.ResponseWriter
	status      int
	contentType string
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 && code >= 200 {
		r.status = code
		r.contentType, _, _ = strings.Cut(r.Header().Get("Content-Type"), ";")
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.WriteHeader(http.StatusOK)
	}
	return r.ResponseWriter.Write(b)
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }
