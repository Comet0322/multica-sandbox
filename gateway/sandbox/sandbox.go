// Package sandbox ties a request to the sandbox it comes from. It asks the
// sandbox service which running sandbox the caller's address belongs to
// (GET /v1/resolve, with a resolver client's key) and reads the task the
// sandbox manager wrote in that sandbox's metadata when its pod picked the
// task up. A task token is then good only from the sandbox running its task:
// one copied out of its pod is refused anywhere else.
//
// The service resolves an address within one namespace; the gateway asks
// each namespace it is given, in order, and pod addresses are unique across
// a cluster, so at most one answers. Nothing is cached: pod addresses are
// reused.
package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"

	"sandbox-gateway/policy"
)

// TaskKey is the metadata key the sandbox manager writes the running task's
// ID under.
const TaskKey = "sandbox-manager/task"

// Resolver asks the sandbox service where a caller runs.
type Resolver struct {
	// URL is the service's lifecycle API, http://host:port.
	URL string
	// Key is a resolver client's key there.
	Key string
	// Client is the sandbox manager's client name in the service: only its
	// sandboxes are trusted to say which task they run.
	Client string
	// Namespaces are the namespaces the manager's sandboxes run in.
	Namespaces []string
	HTTP       *http.Client
}

type resolved struct {
	Client   string            `json:"client"`
	State    string            `json:"state"`
	Metadata map[string]string `json:"metadata"`
}

// TaskAt returns the task the manager's sandbox at ip runs, "" when no
// running sandbox of the manager has the address.
func (r *Resolver) TaskAt(ctx context.Context, ip string) (string, error) {
	for _, ns := range r.Namespaces {
		q := url.Values{"namespace": {ns}, "ip": {ip}}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL+"/v1/resolve?"+q.Encode(), nil)
		if err != nil {
			return "", err
		}
		req.Header.Set("OPEN-SANDBOX-API-KEY", r.Key)
		resp, err := r.HTTP.Do(req)
		if err != nil {
			return "", fmt.Errorf("resolve %s: %w", ip, err)
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		switch {
		case resp.StatusCode == http.StatusNotFound:
			continue
		case resp.StatusCode != http.StatusOK:
			return "", fmt.Errorf("resolve %s: HTTP %d", ip, resp.StatusCode)
		}
		var sb resolved
		if err := json.Unmarshal(raw, &sb); err != nil {
			return "", fmt.Errorf("resolve %s: %w", ip, err)
		}
		if sb.Client != r.Client || sb.State != "Running" {
			return "", nil
		}
		return sb.Metadata[TaskKey], nil
	}
	return "", nil
}

// Tasks is where the facts of a token's task come from.
type Tasks interface {
	TaskFacts(ctx context.Context, ticket string) (policy.TaskFacts, error)
}

type ctxKey struct{}

// at is what a request's address resolved to.
type at struct {
	task string
	err  error
}

// Bind resolves the address of every request before next serves it.
func (r *Resolver) Bind(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		host, _, err := net.SplitHostPort(req.RemoteAddr)
		if err != nil {
			host = req.RemoteAddr
		}
		task, err := r.TaskAt(req.Context(), host)
		next.ServeHTTP(w, req.WithContext(context.WithValue(req.Context(), ctxKey{}, at{task: task, err: err})))
	})
}

// Bound gives the facts of a token's task only for a request from the
// sandbox running it (see Bind); any other request's token names no task,
// so the policy denies it.
type Bound struct {
	Tasks Tasks
	Log   *slog.Logger
}

// ErrUnbound is the error of a request Bind did not resolve.
var ErrUnbound = errors.New("the request's address was not resolved")

// TaskFacts returns the facts of the token's task when the request comes
// from the sandbox running that task.
func (b Bound) TaskFacts(ctx context.Context, ticket string) (policy.TaskFacts, error) {
	f, err := b.Tasks.TaskFacts(ctx, ticket)
	if err != nil || f.State == policy.TaskUnknown {
		return f, err
	}
	where, ok := ctx.Value(ctxKey{}).(at)
	switch {
	case !ok:
		return policy.TaskFacts{}, ErrUnbound
	case where.err != nil:
		b.Log.Warn("a task token refused: the sandbox service cannot say where the request comes from", "task", f.TaskID, "error", where.err.Error())
		return policy.TaskFacts{}, nil
	case where.task != f.TaskID:
		b.Log.Warn("a task token refused: the request does not come from the sandbox running its task", "task", f.TaskID, "sandbox_task", where.task)
		return policy.TaskFacts{}, nil
	}
	return f, nil
}
